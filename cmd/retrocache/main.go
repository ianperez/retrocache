package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	// Embed IANA timezone database so time.LoadLocation("Europe/Paris") works inside distroless containers.
	_ "time/tzdata"

	"github.com/ianperez/retrocache/internal/api"
	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/logging"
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
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServe(configPath)
		},
	}

	statsCmd := &cobra.Command{
		Use:   "stats",
		Short: "Print local database and media cache statistics",
		RunE: func(cmd *cobra.Command, _ []string) error {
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

	rootCmd.AddCommand(serveCmd, statsCmd, versionCmd)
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

	apiServer := api.NewServer(cfg, store, cas, flusher, systems, ssService, quota, logger)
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

	// 2. Cancel background context (triggers final hit flush + stops SWR/sweeper)
	cancelRoot()

	// 3. Wait for all background workers (hit flusher, LRU sweeper, SWR workers)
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
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(st)
}
