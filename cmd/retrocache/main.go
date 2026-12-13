package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	"github.com/ianperez/retrocache/internal/prewarm"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
	"github.com/spf13/cobra"
)

const version = "0.1.0-dev"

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
		RunE: func(_ *cobra.Command, _ []string) error {
			return runServe(configPath)
		},
	}

	statsCmd := &cobra.Command{
		Use:   "stats",
		Short: "Print local database and media cache statistics",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runStats(configPath)
		},
	}

	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print RetroCache version",
		Run: func(_ *cobra.Command, _ []string) {
			fmt.Printf("retrocache %s\n", version)
		},
	}

	// --- import command group ---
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
			return runImportLibretro(cmd.Context(), configPath, prewarm.LibretroOptions{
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
			return runImportLaunchBox(cmd.Context(), configPath, prewarm.LaunchBoxOptions{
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
		esdeDir          string
		esdeRomsDir      string
		esdeSystem       string
		esdeFormat       string
		esdeImportMedia  bool
		esdeMaxHashBytes int64
	)
	importESDECmd := &cobra.Command{
		Use:   "esde",
		Short: "Import an existing ES-DE (gamelist.xml + downloaded_media) or Skyscraper cache",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runImportESDE(cmd.Context(), configPath, prewarm.ESDEOptions{
				ESDEDir:      esdeDir,
				RomsDir:      esdeRomsDir,
				SystemSlug:   esdeSystem,
				Format:       esdeFormat,
				ImportMedia:  esdeImportMedia,
				MaxHashBytes: esdeMaxHashBytes,
			})
		},
	}
	importESDECmd.Flags().StringVar(&esdeDir, "esde-dir", "", "Path to ES-DE directory (or Skyscraper cache directory)")
	importESDECmd.Flags().StringVar(&esdeRomsDir, "roms-dir", "", "Optional path to ROMs root directory for hash indexing")
	importESDECmd.Flags().StringVar(&esdeSystem, "system", "", "Optional single system slug filter")
	importESDECmd.Flags().StringVar(&esdeFormat, "format", "esde", "Library format: esde or skyscraper")
	importESDECmd.Flags().BoolVar(&esdeImportMedia, "import-media", true, "Ingest local artwork/videos into CAS")
	importESDECmd.Flags().Int64Var(&esdeMaxHashBytes, "max-hash-bytes", prewarm.DefaultMaxHashBytes, "Skip full hashing for ROMs larger than N bytes (0 = hash all)")
	_ = importESDECmd.MarkFlagRequired("esde-dir")

	importCmd.AddCommand(importLibretroCmd, importLaunchBoxCmd, importESDECmd)

	// --- snapshot command group ---
	snapshotCmd := &cobra.Command{
		Use:   "snapshot",
		Short: "Export and import portable, credential-free .tar.zst cache snapshots",
	}

	var (
		snapOut       string
		snapMetaOnly  bool
		snapSources   string
		snapMedia     string
		snapIncludeSS bool
	)
	snapshotExportCmd := &cobra.Command{
		Use:   "export",
		Short: "Export a portable .tar.zst snapshot (excludes ScreenScraper data by default)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSnapshotExport(cmd.Context(), configPath, prewarm.SnapshotExportOptions{
				OutputPath:           snapOut,
				RetroCacheVersion:    version,
				MetadataOnly:         snapMetaOnly,
				Sources:              splitCSV(snapSources),
				MediaTypes:           splitCSV(snapMedia),
				IncludeScreenScraper: snapIncludeSS,
				WarningWriter:        os.Stderr,
			})
		},
	}
	snapshotExportCmd.Flags().StringVarP(&snapOut, "output", "o", "", "Output .tar.zst file path")
	snapshotExportCmd.Flags().BoolVar(&snapMetaOnly, "metadata-only", false, "Export metadata database only (omit binary media blobs)")
	snapshotExportCmd.Flags().StringVar(&snapSources, "sources", "", "Comma-separated source filter (e.g. libretro,launchbox,esde)")
	snapshotExportCmd.Flags().StringVar(&snapMedia, "media-types", "", "Comma-separated media types to include (e.g. box-2D,ss,wheel)")
	snapshotExportCmd.Flags().BoolVar(&snapIncludeSS, "include-screenscraper", false, "Include ScreenScraper-sourced cache entries (personal backup only; NOT redistributable)")
	_ = snapshotExportCmd.MarkFlagRequired("output")

	var snapIn string
	snapshotImportCmd := &cobra.Command{
		Use:   "import",
		Short: "Import and merge a portable .tar.zst snapshot into the local cache",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSnapshotImport(cmd.Context(), configPath, prewarm.SnapshotImportOptions{
				InputPath: snapIn,
			})
		},
	}
	snapshotImportCmd.Flags().StringVarP(&snapIn, "input", "i", "", "Input .tar.zst snapshot path")
	_ = snapshotImportCmd.MarkFlagRequired("input")

	snapshotCmd.AddCommand(snapshotExportCmd, snapshotImportCmd)

	// --- prewarm trickle command ---
	var (
		pwRomsDir    string
		pwDAT        string
		pwMissingDB  bool
		pwSystem     string
		pwMedia      string
		pwDaemon     bool
		pwLimit      int
		pwMaxHash    int64
	)
	prewarmCmd := &cobra.Command{
		Use:   "prewarm",
		Short: "Quota-aware PriorityLow background trickle pre-warmer for ScreenScraper",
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
			return runPrewarm(cmd.Context(), configPath, prewarm.TrickleRequest{
				Mode:         mode,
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
	prewarmCmd.Flags().BoolVar(&pwMissingDB, "missing-db", false, "Enrich canonical DB games not yet fetched from ScreenScraper")
	prewarmCmd.Flags().StringVar(&pwSystem, "system", "", "Optional system slug filter")
	prewarmCmd.Flags().StringVar(&pwMedia, "media", "", "Comma-separated media types to also fetch (e.g. box-2D,ss,wheel)")
	prewarmCmd.Flags().BoolVar(&pwDaemon, "daemon", false, "Sleep until midnight CET/CEST quota reset and resume automatically")
	prewarmCmd.Flags().IntVar(&pwLimit, "limit", 0, "Maximum number of games to process (0 = default)")
	prewarmCmd.Flags().Int64Var(&pwMaxHash, "max-hash-bytes", prewarm.DefaultMaxHashBytes, "Skip full hashing for ROMs larger than N bytes")

	rootCmd.AddCommand(serveCmd, statsCmd, importCmd, snapshotCmd, prewarmCmd, versionCmd)
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func runServe(configPath string) error {
	cfg, err := config.Load(configPath)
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

	var scheduler *upstream.Scheduler
	quota := upstream.NewQuotaGuard(
		rootCtx,
		"screenscraper",
		store,
		cfg.ScreenScraper.MaxThreads,
		cfg.ScreenScraper.DailyQuotaReservePct,
		func(newThreads int) {
			if scheduler != nil {
				scheduler.SetMaxThreads(newThreads)
			}
		},
		logger,
	)
	scheduler = upstream.NewScheduler(rootCtx, cfg.ScreenScraper.MaxThreads, cfg.ScreenScraper.MaxRPM, quota, logger)

	var upstreamDNS string
	if cfg.MITM.Enabled || cfg.MITM.UpstreamDNS != "" {
		upstreamDNS = cfg.MITM.UpstreamDNS
	}
	httpClient := upstream.NewHTTPClient(upstream.TransportOptions{
		UpstreamDNS: upstreamDNS,
	})
	ssClient := screenscraper.NewClient(cfg, httpClient, scheduler, quota, logger)
	ssService := screenscraper.NewService(cfg, store, cas, flusher, systems, ssClient, scheduler, quota, logger)
	trickleMgr := prewarm.NewTrickleManager(rootCtx, store, systems, ssService, logger)

	apiServer := api.NewServer(cfg, store, cas, flusher, systems, ssService, quota, logger)
	apiServer.SetTrickleManager(trickleMgr)
	httpSrv := apiServer.NewHTTPServer()

	// Start background maintenance goroutines (hit flusher + periodic expired cleanup & LRU sweep).
	var bgWG sync.WaitGroup
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		flusher.RunPeriodic(rootCtx, cfg.Storage.HitFlushInterval.Duration)
	}()

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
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
	}()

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

	var serveErr error
	select {
	case sig := <-sigCh:
		logger.Info("shutdown signal received", "signal", sig.String())
	case err := <-errCh:
		serveErr = err
	}

	// Deterministic graceful shutdown order:
	// 1. Drain HTTP server
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 15*time.Second)
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("http server shutdown error", "error", err)
	}
	cancelShutdown()

	// 2. Cancel background context (triggers final hit flush + stops SWR/sweeper/trickle)
	cancelRoot()

	// 3. Wait for all background workers (hit flusher, LRU sweeper, trickle job, SWR workers)
	trickleMgr.Wait()
	bgWG.Wait()
	scheduler.Wait()

	// 4. Close SQLite read pool, then write pool
	if err := store.Close(); err != nil {
		logger.Warn("sqlite close error", "error", err)
	}
	logger.Info("retrocache stopped cleanly")
	return serveErr
}

func runStats(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		return err
	}
	ctx := context.Background()
	store, err := storage.Open(ctx, cfg.Storage.DBPath, systems)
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
	cfg, systems, store, _, logger, err := openCLIEnv(ctx, configPath, false)
	if err != nil {
		return err
	}
	defer store.Close()
	_ = cfg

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
	var scheduler *upstream.Scheduler
	quota := upstream.NewQuotaGuard(runCtx, "screenscraper", store, cfg.ScreenScraper.MaxThreads, cfg.ScreenScraper.DailyQuotaReservePct, func(n int) {
		if scheduler != nil {
			scheduler.SetMaxThreads(n)
		}
	}, logger)
	scheduler = upstream.NewScheduler(runCtx, cfg.ScreenScraper.MaxThreads, cfg.ScreenScraper.MaxRPM, quota, logger)
	defer func() {
		stop()
		scheduler.Wait()
	}()

	httpClient := upstream.NewHTTPClient(upstream.TransportOptions{})
	ssClient := screenscraper.NewClient(cfg, httpClient, scheduler, quota, logger)
	ssService := screenscraper.NewService(cfg, store, cas, flusher, systems, ssClient, scheduler, quota, logger)

	mgr := prewarm.NewTrickleManager(runCtx, store, systems, ssService, logger)
	status, err := mgr.RunSync(runCtx, req)
	if err != nil {
		return err
	}
	return printJSON(status)
}

func openCLIEnv(ctx context.Context, configPath string, withCAS bool) (*config.Config, *config.SystemRegistry, *storage.Store, *storage.MediaCAS, *slog.Logger, error) {
	cfg, err := config.Load(configPath)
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
	for _, part := range strings.Split(raw, ",") {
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
