package api_test

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ianperez/retrocache/internal/api"
	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
	_ "modernc.org/sqlite"
)

type offlineAPIEnv struct {
	ctx     context.Context
	cfg     *config.Config
	systems *config.SystemRegistry
	store   *storage.Store
	cas     *storage.MediaCAS
	flusher *storage.HitFlusher
	quota   *upstream.QuotaGuard
	ssSvc   *screenscraper.Service
	agg     *provider.Aggregator
	srv     *api.Server
	handler http.Handler
	logger  *slog.Logger
}

func newOfflineAPI(t *testing.T, mutateCfg func(*config.Config)) *offlineAPIEnv {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "retrocache.db")
	cfg.Storage.MediaDir = filepath.Join(tmp, "media")
	if mutateCfg != nil {
		mutateCfg(cfg)
	}
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	store, err := storage.Open(ctx, cfg.Storage.DBPath, systems)
	if err != nil {
		cancel()
		t.Fatalf("storage.Open: %v", err)
	}
	return newOfflineAPIWithStore(t, ctx, cancel, cfg, systems, store)
}

func newOfflineAPIWithStore(
	t *testing.T,
	ctx context.Context,
	cancel context.CancelFunc,
	cfg *config.Config,
	systems *config.SystemRegistry,
	store *storage.Store,
) *offlineAPIEnv {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cas, err := storage.NewMediaCAS(store, cfg.Storage.MediaDir, logger)
	if err != nil {
		_ = store.Close()
		cancel()
		t.Fatalf("NewMediaCAS: %v", err)
	}
	flusher := storage.NewHitFlusher(store, logger)
	quota := upstream.NewQuotaGuard(ctx, "screenscraper", store, 2, 20, nil, logger)
	sched := upstream.NewScheduler(ctx, 2, 600, quota, logger)
	ssClient := screenscraper.NewClient(cfg, upstream.NewHTTPClient(upstream.TransportOptions{AllowLoopback: true}), quota, logger)
	ssSvc := screenscraper.NewService(cfg, store, cas, flusher, systems, ssClient, sched, quota, logger)
	agg := provider.NewAggregator(cfg, store, cas, flusher, systems, ssSvc, nil, nil, nil, logger)
	t.Cleanup(func() {
		cancel()
		sched.Wait()
		_ = store.Close()
	})
	srv := api.NewServer(cfg, store, cas, flusher, systems, ssSvc, agg, quota, logger)
	return &offlineAPIEnv{
		ctx:     ctx,
		cfg:     cfg,
		systems: systems,
		store:   store,
		cas:     cas,
		flusher: flusher,
		quota:   quota,
		ssSvc:   ssSvc,
		agg:     agg,
		srv:     srv,
		handler: srv.Handler(),
		logger:  logger,
	}
}

func assertIndexUsed(t *testing.T, dbPath string, checks []struct{ query, wantIndex string }) {
	t.Helper()
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	defer rawDB.Close()

	for _, tc := range checks {
		rows, err := rawDB.Query(tc.query)
		if err != nil {
			t.Fatalf("explain %q failed: %v", tc.query, err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err == nil {
				plan.WriteString(detail + "\n")
			}
		}
		_ = rows.Close()
		out := plan.String()
		if !strings.Contains(out, tc.wantIndex) || strings.Contains(out, "TEMP B-TREE") {
			t.Fatalf("bad query plan for %q:\n%s", tc.query, out)
		}
	}
}
