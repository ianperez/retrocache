package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	// Embed IANA timezone database so time.LoadLocation("Europe/Paris") works inside distroless containers.
	_ "time/tzdata"

	"github.com/ianperez/retrocache/internal/api"
	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/logging"
	"github.com/ianperez/retrocache/internal/mitm"
	"github.com/ianperez/retrocache/internal/prewarm"
	"github.com/ianperez/retrocache/internal/provider"
	"github.com/ianperez/retrocache/internal/provider/hasheous"
	"github.com/ianperez/retrocache/internal/provider/igdb"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/provider/steamgriddb"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
	"github.com/spf13/cobra"
)

var version = "0.4.0-dev"

func main() {
	var configPath string

	rootCmd := &cobra.Command{
		Use:   "retrocache",
		Short: "Self-hosted retro game metadata caching proxy and aggregator",
	}
	rootCmd.PersistentFlags().StringVarP(&configPath, "config", "c", "", "Path to YAML configuration file")

	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the RetroCache HTTP proxy and unified REST API server",
		RunE:  func(_ *cobra.Command, _ []string) error { return runServe(configPath) },
	}
	statsCmd := &cobra.Command{
		Use:   "stats",
		Short: "Print local database and media cache statistics",
		RunE:  func(cmd *cobra.Command, _ []string) error { return runStats(cmd.Context(), configPath) },
	}
	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print RetroCache version",
		Run:   func(_ *cobra.Command, _ []string) { fmt.Printf("retrocache %s\n", version) },
	}
	healthcheckCmd := &cobra.Command{
		Use:          "healthcheck",
		Short:        "Probe the running RetroCache server's /v1/health endpoint (for Docker HEALTHCHECK)",
		SilenceUsage: true,
		RunE:         func(_ *cobra.Command, _ []string) error { return runHealthcheck(configPath) },
	}

	rootCmd.AddCommand(
		serveCmd,
		statsCmd,
		newImportCmd(&configPath),
		newSnapshotCmd(&configPath),
		newPrewarmCmd(&configPath),
		newBackfillRatingsCmd(&configPath),
		newCACmd(&configPath),
		healthcheckCmd,
		versionCmd,
	)
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func newImportCmd(configPath *string) *cobra.Command {
	importCmd := &cobra.Command{
		Use:   "import",
		Short: "Pre-warm RetroCache from open databases or local scraper libraries",
	}

	var (
		lrPath        string
		lrSystem      string
		lrBatch       int
		lrSkipUnknown bool
	)
	importLibretroCmd := &cobra.Command{
		Use:   "libretro",
		Short: "Import ClrMamePro/Logiqx XML .dat, .zip DAT archives, or RetroArch .rdb files",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runImportLibretro(cmd.Context(), *configPath, prewarm.LibretroOptions{
				Path:               lrPath,
				SystemSlug:         lrSystem,
				BatchSize:          lrBatch,
				SkipUnknownSystems: lrSkipUnknown,
			})
		},
	}
	importLibretroCmd.Flags().StringVar(&lrPath, "path", "", "Path to a .dat/.zip/.rdb file or directory")
	importLibretroCmd.Flags().StringVar(&lrSystem, "system", "", "Optional explicit system slug override")
	importLibretroCmd.Flags().IntVar(&lrBatch, "batch-size", 2000, "SQLite batch transaction size")
	importLibretroCmd.Flags().BoolVar(&lrSkipUnknown, "skip-unknown-systems", false, "Skip files whose system cannot be resolved")
	_ = importLibretroCmd.MarkFlagRequired("path")

	var (
		lbFile     string
		lbDownload bool
		lbSystems  string
		lbBatch    int
	)
	importLaunchBoxCmd := &cobra.Command{
		Use:   "launchbox",
		Short: "Import LaunchBox Metadata.zip or Metadata.xml",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runImportLaunchBox(cmd.Context(), *configPath, prewarm.LaunchBoxOptions{
				FilePath:      lbFile,
				Download:      lbDownload,
				SystemsFilter: splitCSV(lbSystems),
				BatchSize:     lbBatch,
			})
		},
	}
	importLaunchBoxCmd.Flags().StringVar(&lbFile, "file", "", "Path to LaunchBox Metadata.zip or Metadata.xml")
	importLaunchBoxCmd.Flags().BoolVar(&lbDownload, "download", false, "Download official public Metadata.zip from LaunchBox")
	importLaunchBoxCmd.Flags().StringVar(&lbSystems, "systems", "", "Comma-separated system slugs to import (default: all known)")
	importLaunchBoxCmd.Flags().IntVar(&lbBatch, "batch-size", 2000, "SQLite batch transaction size")

	var (
		esdeDir            string
		esdeRomsDir        string
		esdeSystem         string
		esdeFormat         string
		esdeImportMedia    bool
		esdeImportMetadata bool
		esdeMaxHashBytes   int64
	)
	importESDECmd := &cobra.Command{
		Use:   "esde",
		Short: "Import media and ROM hashes (and optionally metadata) from an existing ES-DE or Skyscraper cache",
		Long: `Import an existing ES-DE (gamelist.xml + downloaded_media) or Skyscraper cache into RetroCache.

By default, only local media assets and ROM hashes are imported (--import-metadata=false) because
ES-DE gamelist.xml does not record its upstream scraping source and may contain unscraped filenames,
region-tagged titles, or incomplete/stale scrapes. Pass --import-metadata to include text metadata
as a low-priority fallback (rank 55 < LaunchBox 70).`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runImportESDE(cmd.Context(), *configPath, prewarm.ESDEOptions{
				ESDEDir:        esdeDir,
				RomsDir:        esdeRomsDir,
				SystemSlug:     esdeSystem,
				Format:         esdeFormat,
				ImportMedia:    esdeImportMedia,
				ImportMetadata: esdeImportMetadata,
				MaxHashBytes:   esdeMaxHashBytes,
			})
		},
	}
	importESDECmd.Flags().StringVar(&esdeDir, "esde-dir", "", "Path to ES-DE directory (or Skyscraper cache directory)")
	importESDECmd.Flags().StringVar(&esdeRomsDir, "roms-dir", "", "Optional path to ROMs root directory for hash indexing")
	importESDECmd.Flags().StringVar(&esdeSystem, "system", "", "Optional single system slug filter")
	importESDECmd.Flags().StringVar(&esdeFormat, "format", "esde", "Library format: esde or skyscraper")
	importESDECmd.Flags().BoolVar(&esdeImportMedia, "import-media", true, "Ingest local artwork/videos into CAS")
	importESDECmd.Flags().BoolVar(&esdeImportMetadata, "import-metadata", false, "Also import gamelist/db text metadata as a low-priority fallback (rank 55 < LaunchBox 70)")
	importESDECmd.Flags().Int64Var(&esdeMaxHashBytes, "max-hash-bytes", prewarm.DefaultMaxHashBytes, "Skip full hashing for ROMs larger than N bytes (0 = hash all)")
	_ = importESDECmd.MarkFlagRequired("esde-dir")

	importCmd.AddCommand(importLibretroCmd, importLaunchBoxCmd, importESDECmd)
	return importCmd
}

func newSnapshotCmd(configPath *string) *cobra.Command {
	snapshotCmd := &cobra.Command{
		Use:   "snapshot",
		Short: "Export and import portable, credential-free .tar.zst cache snapshots",
	}

	var (
		snapOut               string
		snapMetaOnly          bool
		snapSources           string
		snapMedia             string
		snapIncludeRestricted bool
	)
	snapshotExportCmd := &cobra.Command{
		Use:   "export",
		Short: "Export a portable .tar.zst snapshot (excludes restricted third-party API providers by default)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSnapshotExport(cmd.Context(), *configPath, prewarm.SnapshotExportOptions{
				OutputPath:        snapOut,
				RetroCacheVersion: version,
				MetadataOnly:      snapMetaOnly,
				Sources:           splitCSV(snapSources),
				MediaTypes:        splitCSV(snapMedia),
				IncludeRestricted: snapIncludeRestricted,
				WarningWriter:     os.Stderr,
			})
		},
	}
	snapshotExportCmd.Flags().StringVarP(&snapOut, "output", "o", "", "Output .tar.zst file path")
	snapshotExportCmd.Flags().BoolVar(&snapMetaOnly, "metadata-only", false, "Export metadata database only (omit binary media blobs)")
	snapshotExportCmd.Flags().StringVar(&snapSources, "sources", "", "Comma-separated source filter (e.g. libretro,launchbox,esde,hasheous)")
	snapshotExportCmd.Flags().StringVar(&snapMedia, "media-types", "", "Comma-separated media types to include (e.g. box-2D,ss,wheel)")
	snapshotExportCmd.Flags().BoolVar(&snapIncludeRestricted, "include-restricted", false, "Include restricted third-party API cache entries (screenscraper, igdb, steamgriddb; personal backup only, NOT redistributable)")
	_ = snapshotExportCmd.MarkFlagRequired("output")

	var snapIn string
	snapshotImportCmd := &cobra.Command{
		Use:   "import",
		Short: "Import and merge a portable .tar.zst snapshot into the local cache",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSnapshotImport(cmd.Context(), *configPath, prewarm.SnapshotImportOptions{
				InputPath: snapIn,
			})
		},
	}
	snapshotImportCmd.Flags().StringVarP(&snapIn, "input", "i", "", "Input .tar.zst snapshot path")
	_ = snapshotImportCmd.MarkFlagRequired("input")

	snapshotCmd.AddCommand(snapshotExportCmd, snapshotImportCmd)
	return snapshotCmd
}

func newPrewarmCmd(configPath *string) *cobra.Command {
	var (
		pwRomsDir   string
		pwDAT       string
		pwMissingDB bool
		pwProvider  string
		pwSystem    string
		pwMedia     string
		pwDaemon    bool
		pwLimit     int
		pwMaxHash   int64
	)
	prewarmCmd := &cobra.Command{
		Use:   "prewarm",
		Short: "Quota-aware PriorityLow background trickle pre-warmer (ScreenScraper, Hasheous, or IGDB)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			mode := "missing_db"
			targetPath := ""
			switch {
			case pwRomsDir != "":
				mode = "roms_dir"
				targetPath = pwRomsDir
			case pwDAT != "":
				mode = "dat"
				targetPath = pwDAT
			case pwMissingDB:
				mode = "missing_db"
			}
			return runPrewarm(cmd.Context(), *configPath, prewarm.TrickleRequest{
				Mode:         mode,
				Provider:     pwProvider,
				Path:         targetPath,
				SystemSlug:   pwSystem,
				MediaTypes:   splitCSV(pwMedia),
				MaxHashBytes: pwMaxHash,
				Daemon:       pwDaemon,
				Limit:        pwLimit,
			})
		},
	}
	prewarmCmd.Flags().StringVar(&pwRomsDir, "roms-dir", "", "Walk ROM directory <roms>/<sys>/* to trickle pre-warm")
	prewarmCmd.Flags().StringVar(&pwDAT, "dat", "", "Parse ClrMamePro/Logiqx XML .dat or .zip DAT file to trickle pre-warm")
	prewarmCmd.Flags().BoolVar(&pwMissingDB, "missing-db", false, "Enrich canonical DB games not yet fetched from the target provider")
	prewarmCmd.Flags().StringVar(&pwProvider, "provider", "screenscraper", "Target metadata provider: screenscraper, hasheous, or igdb")
	prewarmCmd.Flags().StringVar(&pwSystem, "system", "", "Optional system slug filter")
	prewarmCmd.Flags().StringVar(&pwMedia, "media", "", "Comma-separated media types to also fetch (e.g. box-2D,ss,wheel)")
	prewarmCmd.Flags().BoolVar(&pwDaemon, "daemon", false, "Sleep until midnight CET/CEST quota reset and resume automatically")
	prewarmCmd.Flags().IntVar(&pwLimit, "limit", 0, "Maximum number of games to process (0 = default)")
	prewarmCmd.Flags().Int64Var(&pwMaxHash, "max-hash-bytes", prewarm.DefaultMaxHashBytes, "Skip full hashing for ROMs larger than N bytes")
	return prewarmCmd
}

func newBackfillRatingsCmd(configPath *string) *cobra.Command {
	var (
		brProvider  string
		brBatchSize int
	)
	cmd := &cobra.Command{
		Use:   "backfill-ratings",
		Short: "Offline-backfill canonical age_ratings from cached provider_responses (zero API calls)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runBackfillRatings(cmd.Context(), *configPath, prewarm.BackfillRatingsOptions{
				Provider:  brProvider,
				BatchSize: brBatchSize,
			})
		},
	}
	cmd.Flags().StringVar(&brProvider, "provider", "all", "Cached provider to scan: screenscraper, igdb, or all")
	cmd.Flags().IntVar(&brBatchSize, "batch-size", 500, "Number of cached provider responses processed per batch")
	return cmd
}

func newCACmd(configPath *string) *cobra.Command {
	caCmd := &cobra.Command{
		Use:   "ca",
		Short: "Manage the local MITM Root CA certificate (init, export, info)",
	}

	caInitCmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize (or load existing) MITM Root CA in mitm.ca_dir",
		RunE:  func(_ *cobra.Command, _ []string) error { return runCAInit(*configPath) },
	}

	var caExportOut string
	caExportCmd := &cobra.Command{
		Use:   "export",
		Short: "Export the public MITM Root CA certificate PEM (read-only)",
		RunE:  func(_ *cobra.Command, _ []string) error { return runCAExport(*configPath, caExportOut) },
	}
	caExportCmd.Flags().StringVarP(&caExportOut, "output", "o", "", "Output PEM file path (default: stdout)")

	caInfoCmd := &cobra.Command{
		Use:   "info",
		Short: "Display MITM Root CA subject, fingerprint, validity, and paths (read-only)",
		RunE:  func(_ *cobra.Command, _ []string) error { return runCAInfo(*configPath) },
	}

	caCmd.AddCommand(caInitCmd, caExportCmd, caInfoCmd)
	return caCmd
}

func resolveConfigPath(flagVal string) string {
	if strings.TrimSpace(flagVal) != "" {
		return flagVal
	}
	return strings.TrimSpace(os.Getenv("RETROCACHE_CONFIG"))
}

func buildProviders(
	rootCtx context.Context,
	cfg *config.Config,
	store *storage.Store,
	cas *storage.MediaCAS,
	flusher *storage.HitFlusher,
	systems *config.SystemRegistry,
	logger *slog.Logger,
) (*screenscraper.Service, *provider.Aggregator, *upstream.QuotaGuard, func()) {
	var upstreamDNS string
	if cfg.MITM.Enabled || cfg.MITM.UpstreamDNS != "" {
		upstreamDNS = cfg.MITM.UpstreamDNS
	}

	var waitFns []func()

	// 1. ScreenScraper
	var ssScheduler *upstream.Scheduler
	quota := upstream.NewQuotaGuard(
		rootCtx,
		"screenscraper",
		store,
		cfg.ScreenScraper.MaxThreads,
		cfg.ScreenScraper.DailyQuotaReservePct,
		func(newThreads int) {
			if ssScheduler != nil {
				ssScheduler.SetMaxThreads(newThreads)
			}
		},
		logger,
	)
	ssScheduler = upstream.NewScheduler(rootCtx, cfg.ScreenScraper.MaxThreads, cfg.ScreenScraper.MaxRPM, quota, logger)
	waitFns = append(waitFns, ssScheduler.Wait)

	ssHTTP := upstream.NewHTTPClient(upstream.TransportOptions{
		UpstreamDNS:    upstreamDNS,
		AllowedDomains: upstream.AppendURLHost([]string{"screenscraper.fr"}, cfg.ScreenScraper.BaseURL),
		AddHopHeader:   cfg.MITM.Enabled,
	})
	ssClient := screenscraper.NewClient(cfg, ssHTTP, quota, logger)
	ssService := screenscraper.NewService(cfg, store, cas, flusher, systems, ssClient, ssScheduler, quota, logger)

	// 2. Hasheous (keyless)
	var hashSvc *hasheous.Service
	if cfg.IsHasheousEnabled() {
		hashSched := upstream.NewScheduler(rootCtx, cfg.Hasheous.MaxThreads, cfg.Hasheous.MaxRPM, nil, logger)
		waitFns = append(waitFns, hashSched.Wait)
		hashHTTP := upstream.NewHTTPClient(upstream.TransportOptions{
			UpstreamDNS:    upstreamDNS,
			AllowedDomains: upstream.AppendURLHost([]string{"hasheous.org"}, cfg.Hasheous.BaseURL),
		})
		hashSvc = hasheous.NewService(cfg, store, systems, hashHTTP, hashSched, logger)
	}

	// 3. IGDB v4 (Twitch OAuth2)
	var igdbSvc *igdb.Service
	if cfg.IsIGDBEnabled() {
		igdbSched := upstream.NewScheduler(rootCtx, cfg.IGDB.MaxThreads, cfg.IGDB.MaxRPM, nil, logger)
		waitFns = append(waitFns, igdbSched.Wait)
		igdbAllowed := upstream.AppendURLHost([]string{"igdb.com", "twitch.tv"}, cfg.IGDB.BaseURL)
		igdbAllowed = upstream.AppendURLHost(igdbAllowed, cfg.IGDB.AuthURL)
		igdbAllowed = upstream.AppendURLHost(igdbAllowed, cfg.IGDB.ImageBaseURL)

		authHTTP := upstream.NewHTTPClient(upstream.TransportOptions{
			UpstreamDNS:      upstreamDNS,
			AllowedDomains:   igdbAllowed,
			DisableRedirects: true,
		})
		apiHTTP := upstream.NewHTTPClient(upstream.TransportOptions{
			UpstreamDNS:    upstreamDNS,
			AllowedDomains: igdbAllowed,
		})
		mediaHTTP := upstream.NewHTTPClient(upstream.TransportOptions{
			UpstreamDNS:    upstreamDNS,
			AllowedDomains: igdbAllowed,
		})
		tm := igdb.NewTokenManager(cfg.IGDB.AuthURL, cfg.IGDB.ClientID, cfg.IGDB.ClientSecret, authHTTP)
		igdbSvc = igdb.NewService(cfg, store, cas, systems, tm, apiHTTP, mediaHTTP, igdbAllowed, false, igdbSched, logger)
	}

	// 4. SteamGridDB v2 (artwork)
	var sgdbSvc *steamgriddb.Service
	if cfg.IsSteamGridDBEnabled() {
		sgdbSched := upstream.NewScheduler(rootCtx, cfg.SteamGridDB.MaxThreads, cfg.SteamGridDB.MaxRPM, nil, logger)
		waitFns = append(waitFns, sgdbSched.Wait)
		sgdbAllowed := upstream.AppendURLHost([]string{"steamgriddb.com"}, cfg.SteamGridDB.BaseURL)
		apiHTTP := upstream.NewHTTPClient(upstream.TransportOptions{
			UpstreamDNS:    upstreamDNS,
			AllowedDomains: sgdbAllowed,
		})
		mediaHTTP := upstream.NewHTTPClient(upstream.TransportOptions{
			UpstreamDNS:    upstreamDNS,
			AllowedDomains: sgdbAllowed,
		})
		sgdbSvc = steamgriddb.NewService(cfg, store, cas, apiHTTP, mediaHTTP, sgdbAllowed, false, sgdbSched, logger)
	}

	agg := provider.NewAggregator(cfg, store, cas, flusher, systems, ssService, hashSvc, igdbSvc, sgdbSvc, logger)
	waitAll := func() {
		for _, fn := range waitFns {
			fn()
		}
	}
	return ssService, agg, quota, waitAll
}

func runServe(configPath string) error {
	cfg, err := config.Load(resolveConfigPath(configPath))
	if err != nil {
		return err
	}
	logger := logging.New(cfg.Server.LogFormat, cfg.Server.LogLevel, os.Stdout)

	if !cfg.HasServerScreenScraperCreds() {
		logger.Warn("server-side screenscraper devid/devpassword not configured; scrubbed media URLs will require server creds on cache misses")
	}

	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		return err
	}

	rootCtx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()

	store, err := storage.Open(rootCtx, cfg.Storage.DBPath, systems)
	if err != nil {
		return err
	}

	cas, err := storage.NewMediaCAS(store, cfg.Storage.MediaDir, logger)
	if err != nil {
		_ = store.Close()
		return err
	}
	if err := cas.StartupCleanup(rootCtx); err != nil {
		logger.Warn("startup CAS cleanup encountered an error", "error", err)
	}

	flusher := storage.NewHitFlusher(store, logger)

	ssService, agg, quota, waitProviders := buildProviders(rootCtx, cfg, store, cas, flusher, systems, logger)
	trickleMgr := prewarm.NewTrickleManager(rootCtx, store, systems, agg, logger)

	apiServer := api.NewServer(cfg, store, cas, flusher, systems, ssService, agg, quota, logger)
	apiServer.SetVersion(version)
	apiServer.SetTrickleManager(trickleMgr)

	// Start optional MITM listeners synchronously before spawning background goroutines and main HTTP server.
	var mitmMgr *mitm.Manager
	var mitmErrCh <-chan error
	if cfg.MITM.Enabled {
		mitmMgr, err = mitm.NewManager(cfg, ssService, logger)
		if err != nil {
			cancelRoot()
			waitProviders()
			_ = store.Close()
			return fmt.Errorf("init MITM manager: %w", err)
		}
		if err := mitmMgr.Start(); err != nil {
			cancelRoot()
			waitProviders()
			_ = store.Close()
			return fmt.Errorf("start MITM manager: %w", err)
		}
		apiServer.SetMITMProvider(mitmMgr)
		mitmErrCh = mitmMgr.Err()
	}

	httpSrv := apiServer.NewHTTPServer()

	// Start background maintenance goroutines (hit flusher + periodic expired cleanup & LRU sweep).
	var bgWG sync.WaitGroup
	bgWG.Go(func() {
		flusher.RunPeriodic(rootCtx, cfg.Storage.HitFlushInterval.Duration)
	})
	bgWG.Go(func() {
		interval := cfg.Storage.CleanupInterval.Duration
		if interval <= 0 {
			interval = 15 * time.Minute
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-rootCtx.Done():
				return
			case <-ticker.C:
				if purged, err := store.PurgeExpired(rootCtx, time.Now().UTC()); err != nil && rootCtx.Err() == nil {
					logger.Warn("periodic expired cleanup failed", "error", err)
				} else if purged > 0 {
					logger.Info("purged expired cache rows", "count", purged)
				}
				if evicted, err := cas.SweepLRU(rootCtx, flusher, cfg.Storage.MediaPolicies); err != nil && rootCtx.Err() == nil {
					logger.Warn("periodic LRU sweep failed", "error", err)
				} else if evicted > 0 {
					logger.Info("evicted LRU media blobs", "count", evicted)
				}
			}
		}
	})

	errCh := make(chan error, 1)
	go func() {
		logger.Info("starting retrocache server", "listen_addr", cfg.Server.ListenAddr, "db_path", cfg.Storage.DBPath, "media_dir", cfg.Storage.MediaDir)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	var serveErr error
	select {
	case sig := <-sigCh:
		logger.Info("shutdown signal received", "signal", sig.String())
	case err := <-errCh:
		serveErr = err
	case err := <-mitmErrCh:
		logger.Error("MITM listener exited unexpectedly", "error", err)
		serveErr = err
	}

	// Deterministic graceful shutdown order:
	// 1. Drain HTTP server and optional MITM listeners concurrently sharing the 15s budget
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 15*time.Second)
	var srvWG sync.WaitGroup
	srvWG.Go(func() {
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("http server shutdown error", "error", err)
		}
	})
	if mitmMgr != nil {
		srvWG.Go(func() {
			if err := mitmMgr.Shutdown(shutdownCtx); err != nil {
				logger.Warn("mitm server shutdown error", "error", err)
			}
		})
	}
	srvWG.Wait()
	cancelShutdown()

	// 2. Cancel background context (triggers final hit flush + stops SWR/sweeper/trickle)
	cancelRoot()

	// 3. Wait for all background workers (hit flusher, LRU sweeper, trickle job, all provider schedulers)
	trickleMgr.Wait()
	bgWG.Wait()
	waitProviders()

	// 4. Close SQLite read pool, then write pool
	if err := store.Close(); err != nil {
		logger.Warn("sqlite close error", "error", err)
	}
	logger.Info("retrocache stopped cleanly")
	return serveErr
}

func loadCLICA(configPath string, create bool) (*config.Config, *mitm.CA, error) {
	cfg, err := config.Load(resolveConfigPath(configPath))
	if err != nil {
		return nil, nil, err
	}
	logger := logging.New(cfg.Server.LogFormat, cfg.Server.LogLevel, os.Stderr)
	var ca *mitm.CA
	if create {
		ca, err = mitm.LoadOrCreateCA(cfg.MITM.CADir, cfg.MITM.InterceptDomains, logger)
	} else {
		ca, err = mitm.LoadCA(cfg.MITM.CADir, cfg.MITM.InterceptDomains, logger)
	}
	if err != nil {
		return nil, nil, err
	}
	return cfg, ca, nil
}

func caInfoMap(ca *mitm.CA) map[string]any {
	return map[string]any{
		"subject":            ca.Subject(),
		"fingerprint_sha256": ca.FingerprintSHA256(),
		"not_before":         ca.NotBefore().Format(time.RFC3339),
		"not_after":          ca.NotAfter().Format(time.RFC3339),
		"cert_path":          ca.CertPath(),
		"key_path":           ca.KeyPath(),
	}
}

func runCAInit(configPath string) error {
	_, ca, err := loadCLICA(configPath, true)
	if err != nil {
		return err
	}
	return printJSON(caInfoMap(ca))
}

func runCAExport(configPath, outputPath string) error {
	_, ca, err := loadCLICA(configPath, false)
	if err != nil {
		return err
	}
	pemBytes := ca.CertPEM()
	if strings.TrimSpace(outputPath) == "" {
		_, err = os.Stdout.Write(pemBytes)
		return err
	}
	return os.WriteFile(outputPath, pemBytes, 0o644)
}

func runCAInfo(configPath string) error {
	cfg, ca, err := loadCLICA(configPath, false)
	if err != nil {
		return err
	}
	info := caInfoMap(ca)
	info["mitm_enabled"] = cfg.MITM.Enabled
	info["intercept_domains"] = ca.InterceptDomains()
	return printJSON(info)
}

func runHealthcheck(configPath string) error {
	cfg, err := config.Load(resolveConfigPath(configPath))
	if err != nil {
		return err
	}
	probeURL, err := healthcheckURL(cfg.Server.ListenAddr)
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	resp, err := client.Get(probeURL)
	if err != nil {
		return fmt.Errorf("healthcheck request failed: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func healthcheckURL(listenAddr string) (string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil {
		return "", fmt.Errorf("invalid server.listen_addr %q: %w", listenAddr, err)
	}
	switch strings.TrimSpace(host) {
	case "", "0.0.0.0", "*":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/v1/health", nil
}

func runStats(ctx context.Context, configPath string) error {
	_, _, store, _, _, err := openCLIEnv(ctx, configPath, false)
	if err != nil {
		return err
	}
	defer store.Close()

	st, err := store.GetStorageStats(ctx)
	if err != nil {
		return err
	}
	return printJSON(st)
}

func runImportLibretro(ctx context.Context, configPath string, opts prewarm.LibretroOptions) error {
	_, systems, store, _, logger, err := openCLIEnv(ctx, configPath, false)
	if err != nil {
		return err
	}
	defer store.Close()

	stats, err := prewarm.ImportLibretro(ctx, store, systems, opts, logger)
	if err != nil {
		return err
	}
	return printJSON(stats)
}

func runImportLaunchBox(ctx context.Context, configPath string, opts prewarm.LaunchBoxOptions) error {
	_, systems, store, _, logger, err := openCLIEnv(ctx, configPath, false)
	if err != nil {
		return err
	}
	defer store.Close()

	stats, err := prewarm.ImportLaunchBox(ctx, store, systems, opts, logger)
	if err != nil {
		return err
	}
	return printJSON(stats)
}

func runImportESDE(ctx context.Context, configPath string, opts prewarm.ESDEOptions) error {
	if opts.ImportMetadata {
		fmt.Fprintln(os.Stderr, "Warning: importing ES-DE/Skyscraper text metadata as a low-priority fallback (rank 55 < LaunchBox 70). ES-DE gamelist.xml does not record its upstream scraping source and may contain unscraped filenames, region-tagged titles, stale/inaccurate fields, or prior ScreenScraper content.")
	} else {
		fmt.Fprintln(os.Stderr, "Note: importing local media and ROM hashes only (skipping gamelist metadata by default because ES-DE does not record scraping provenance; pass --import-metadata to include it as a low-priority fallback). Note that local media may originate from restricted sources such as ScreenScraper if previously scraped.")
	}

	cfg, systems, store, cas, logger, err := openCLIEnv(ctx, configPath, opts.ImportMedia)
	if err != nil {
		return err
	}
	defer store.Close()

	stats, err := prewarm.ImportESDE(ctx, cfg, store, cas, systems, opts, logger)
	if err != nil {
		return err
	}
	return printJSON(stats)
}

func runSnapshotExport(ctx context.Context, configPath string, opts prewarm.SnapshotExportOptions) error {
	_, _, store, cas, logger, err := openCLIEnv(ctx, configPath, !opts.MetadataOnly)
	if err != nil {
		return err
	}
	defer store.Close()

	flusher := storage.NewHitFlusher(store, logger)
	manifest, err := prewarm.ExportSnapshot(ctx, store, cas, flusher, opts, logger)
	if err != nil {
		return err
	}
	return printJSON(manifest)
}

func runSnapshotImport(ctx context.Context, configPath string, opts prewarm.SnapshotImportOptions) error {
	_, _, store, cas, logger, err := openCLIEnv(ctx, configPath, true)
	if err != nil {
		return err
	}
	defer store.Close()

	res, err := prewarm.ImportSnapshot(ctx, store, cas, opts, logger)
	if err != nil {
		return err
	}
	return printJSON(res)
}

func runPrewarm(ctx context.Context, configPath string, req prewarm.TrickleRequest) error {
	cfg, systems, store, cas, logger, err := openCLIEnv(ctx, configPath, true)
	if err != nil {
		return err
	}
	defer store.Close()

	runCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)

	flusher := storage.NewHitFlusher(store, logger)
	_, agg, _, waitProviders := buildProviders(runCtx, cfg, store, cas, flusher, systems, logger)
	defer func() {
		stop()
		waitProviders()
	}()

	mgr := prewarm.NewTrickleManager(runCtx, store, systems, agg, logger)
	status, err := mgr.RunSync(runCtx, req)
	if err != nil {
		return err
	}
	return printJSON(status)
}

func runBackfillRatings(ctx context.Context, configPath string, opts prewarm.BackfillRatingsOptions) error {
	_, _, store, _, logger, err := openCLIEnv(ctx, configPath, false)
	if err != nil {
		return err
	}
	defer store.Close()

	stats, err := prewarm.BackfillAgeRatings(ctx, store, opts, logger)
	if err != nil {
		return err
	}
	return printJSON(stats)
}

func openCLIEnv(ctx context.Context, configPath string, withCAS bool) (*config.Config, *config.SystemRegistry, *storage.Store, *storage.MediaCAS, *slog.Logger, error) {
	cfg, err := config.Load(resolveConfigPath(configPath))
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	logger := logging.New(cfg.Server.LogFormat, cfg.Server.LogLevel, os.Stderr)
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	store, err := storage.Open(ctx, cfg.Storage.DBPath, systems)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	var cas *storage.MediaCAS
	if withCAS {
		cas, err = storage.NewMediaCAS(store, cfg.Storage.MediaDir, logger)
		if err != nil {
			_ = store.Close()
			return nil, nil, nil, nil, nil, err
		}
	}
	return cfg, systems, store, cas, logger, nil
}

func splitCSV(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
