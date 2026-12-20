package steamgriddb_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/steamgriddb"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

func TestSteamGridDBFallbackErrorDoesNotPoisonNegativeCache(t *testing.T) {
	var gridCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/grids/game/36886":
			gridCalls.Add(1)
			// First call (with dimensions filter) returns empty; fallback call (no dimensions) returns 403!
			if r.URL.Query().Get("dimensions") != "" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`forbidden`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, err := storage.Open(context.Background(), filepath.Join(dir, "sgdb500.db"), systems)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	cas, err := storage.NewMediaCAS(store, filepath.Join(dir, "media"), nil)
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.SteamGridDB.BaseURL = srv.URL + "/api/v2"
	cfg.SteamGridDB.APIKey = "sgdb-key"

	rootCtx, cancel := context.WithCancel(context.Background())
	sched := upstream.NewScheduler(rootCtx, 2, 120, nil, nil)
	defer func() {
		cancel()
		sched.Wait()
	}()

	allowed := upstream.AppendURLHost([]string{"steamgriddb.com"}, srv.URL)
	apiClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowedDomains: allowed, AllowLoopback: true})
	mediaClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowedDomains: allowed, AllowLoopback: true})
	svc := steamgriddb.NewService(cfg, store, cas, apiClient, mediaClient, allowed, true, sched, nil)

	sgdbID := int64(36886)
	gid, err := store.UpsertGame(context.Background(), storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World",
		SteamGridDBID:  &sgdbID,
		Source:         "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	game, err := store.GetGameByID(context.Background(), gid)
	if err != nil {
		t.Fatal(err)
	}

	asset, err := svc.FetchMedia(context.Background(), game, "box-2D", upstream.PriorityHigh)
	if err == nil || asset != nil {
		t.Fatalf("expected error on fallback 500, got (%+v, %v)", asset, err)
	}
	if gridCalls.Load() != 2 {
		t.Fatalf("expected 2 grid calls (primary + fallback), got %d", gridCalls.Load())
	}

	// Second call must NOT hit a poisoned negative media cache; it must query upstream again.
	asset2, err2 := svc.FetchMedia(context.Background(), game, "box-2D", upstream.PriorityHigh)
	if err2 == nil || asset2 != nil {
		t.Fatalf("expected error on second fallback 500, got (%+v, %v)", asset2, err2)
	}
	if gridCalls.Load() != 4 {
		t.Fatalf("fallback HTTP 500 poisoned negative media cache! gridCalls = %d, want 4", gridCalls.Load())
	}
}

func TestSelectBestAssetSinglePassTieBreaking(t *testing.T) {
	items := []steamgriddb.AssetItem{
		{ID: 1, Score: 5, Upvotes: 10, Mime: "image/jpeg", URL: "https://cdn2.steamgriddb.com/1.jpg", NSFW: true},
		{ID: 2, Score: 5, Upvotes: 10, Mime: "image/jpeg", URL: "https://cdn2.steamgriddb.com/2.jpg"},
		{ID: 3, Score: 5, Upvotes: 10, Mime: "image/png", URL: "https://cdn2.steamgriddb.com/3.png"},
		{ID: 4, Score: 5, Upvotes: 10, Mime: "image/png", URL: "https://cdn2.steamgriddb.com/4.png"},
	}
	best, ok := steamgriddb.SelectBestAsset(items, false, false)
	if !ok || best == nil {
		t.Fatalf("expected best asset, got nil")
	}
	// Item 3 beats Item 2 on mimeRank (png > jpeg), and beats Item 4 by preserving input order on exact tie!
	if best.ID != 3 {
		t.Fatalf("best.ID = %d, want 3", best.ID)
	}
}
