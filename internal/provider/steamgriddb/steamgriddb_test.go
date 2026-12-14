package steamgriddb_test

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/steamgriddb"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

func makeTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 30, G: 180, B: 90, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSteamGridDBAutocompleteGridFallbackAndSSRF(t *testing.T) {
	pngBytes := makeTestPNG(t)
	var cdnSawAuth atomic.Bool
	var gridQueries atomic.Int32

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v2/search/autocomplete/"):
			if r.Header.Get("Authorization") != "Bearer sgdb-secret-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"data":[{"id":36886,"name":"Super Mario World","verified":true}]}`))

		case r.URL.Path == "/api/v2/grids/game/36886":
			if r.Header.Get("Authorization") != "Bearer sgdb-secret-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			q := r.URL.Query()
			if q.Get("nsfw") != "false" || q.Get("humor") != "false" || q.Get("epilepsy") != "false" {
				t.Errorf("unexpected safety params: %v", q)
			}
			gridQueries.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if q.Get("dimensions") == "600x900" {
				// Simulate empty 600x900 response -> triggers fallback without dimensions!
				_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"success":true,"data":[
				{"id":1,"score":5,"mime":"image/jpeg","url":"%s/cdn/low.png","nsfw":false,"humor":false,"epilepsy":false},
				{"id":2,"score":50,"mime":"image/png","url":"%s/cdn/best.png","nsfw":false,"humor":false,"epilepsy":false},
				{"id":3,"score":99,"mime":"image/png","url":"%s/cdn/nsfw.png","nsfw":true,"humor":false,"epilepsy":false}
			]}`, srvURL, srvURL, srvURL)

		case r.URL.Path == "/cdn/best.png":
			if r.Header.Get("Authorization") != "" {
				cdnSawAuth.Store(true)
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, err := storage.Open(context.Background(), filepath.Join(dir, "test.db"), systems)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cas, err := storage.NewMediaCAS(store, filepath.Join(dir, "media"), nil)
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.SteamGridDB.BaseURL = srv.URL + "/api/v2"
	cfg.SteamGridDB.APIKey = "sgdb-secret-key"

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

	gid, err := store.UpsertGame(context.Background(), storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World (USA)",
		Source:         "libretro",
	})
	if err != nil {
		t.Fatal(err)
	}
	game, _ := store.GetGameByID(context.Background(), gid)

	asset, err := svc.FetchMedia(context.Background(), game, "covers", upstream.PriorityHigh)
	if err != nil {
		t.Fatalf("FetchMedia failed: %v", err)
	}
	if asset == nil || asset.Blob == nil || asset.Provider != "steamgriddb" || asset.MediaType != "box-2D" {
		t.Fatalf("unexpected asset: %+v", asset)
	}
	if cdnSawAuth.Load() {
		t.Fatal("SteamGridDB CDN download leaked Authorization header!")
	}
	if gridQueries.Load() != 2 {
		t.Fatalf("expected 2 grid calls (600x900 empty + fallback), got %d", gridQueries.Load())
	}

	updated, _ := store.GetGameByID(context.Background(), gid)
	if updated.SteamGridDBID == nil || *updated.SteamGridDBID != 36886 {
		t.Fatalf("expected persisted steamgriddb_id=36886, got %v", updated.SteamGridDBID)
	}
}
