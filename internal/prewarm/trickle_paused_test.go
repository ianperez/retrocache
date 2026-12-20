package prewarm

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
)

func TestTrickleStoppedPausedQuotaDoesNotBlockNewJob(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store, err := storage.Open(ctx, filepath.Join(tmp, "retrocache.db"), systems)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer store.Close()

	cfg := config.Default()
	cfg.ScreenScraper.DevID = "testdev"
	cfg.ScreenScraper.DevPassword = "testpass"
	agg := provider.NewAggregator(cfg, store, nil, nil, systems, &screenscraper.Service{}, nil, nil, nil, logger)
	mgr := NewTrickleManager(ctx, store, systems, agg, logger)
	// Simulate a non-daemon job that stopped in paused_quota (finishWithState sets finished_at > 0 and cancelJob = nil).
	mgr.finishWithState("paused_quota", "quota reserve reached")

	// Cancel() should report false since no goroutine is active.
	if mgr.Cancel() {
		t.Fatal("expected Cancel()=false for stopped paused_quota job")
	}

	// Starting a new job must succeed (NOT return ErrTrickleAlreadyRunning).
	st, err := mgr.RunSync(ctx, TrickleRequest{
		Mode:     "missing_db",
		Provider: "screenscraper",
		Limit:    10,
	})
	if err != nil {
		t.Fatalf("expected new job after stopped paused_quota to succeed, got: %v", err)
	}
	if st.State != "completed" {
		t.Fatalf("new job state = %q, want completed", st.State)
	}
}
