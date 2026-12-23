package igdb_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/igdb"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

func makeTestJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 200, G: 50, B: 50, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestApicalypseEscapingAndTitleCleaning(t *testing.T) {
	escaped := igdb.EscapeApicalypseString("Evil\\Title\"With\nNewline")
	if escaped != `Evil\\Title\"WithNewline` {
		t.Fatalf("unexpected escaped string: %q", escaped)
	}
	if cleaned := igdb.CleanSearchTitle("Legend of Zelda, The - A Link to the Past (USA) [Rev 1].sfc"); cleaned != "The Legend of Zelda - A Link to the Past" {
		t.Fatalf("unexpected cleaned title: %q", cleaned)
	}
}

func TestIGDBAuthRetryLookupAndColdMediaFetch(t *testing.T) {
	jpgBytes := makeTestJPEG(t)
	var tokenCalls, gameCalls, mediaCalls atomic.Int32
	var mediaSawAuth atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth2/token":
			n := tokenCalls.Add(1)
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), "client_secret=SuperSecretTwitchKey") {
				t.Errorf("expected form-encoded client_secret in POST body")
			}
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = w.Write([]byte(`{"access_token":"tok_expired_1","expires_in":60,"token_type":"bearer"}`))
			} else {
				_, _ = w.Write([]byte(`{"access_token":"tok_fresh_2","expires_in":3600,"token_type":"bearer"}`))
			}

		case r.URL.Path == "/v4/games":
			gameCalls.Add(1)
			if r.Header.Get("Client-ID") != "twitch-client-id" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			// Simulate expired first token -> 401 -> automatic refresh & retry!
			if r.Header.Get("Authorization") == "Bearer tok_expired_1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") != "Bearer tok_fresh_2" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{
				"id": 1070,
				"name": "Super Mario World",
				"alternative_names": [{"name": "Super Mario Bros. 4"}],
				"summary": "Mario and Yoshi explore Dinosaur Land.",
				"first_release_date": 659145600,
				"genres": [{"name": "Platform"}],
				"involved_companies": [
					{"developer": true, "publisher": false, "company": {"name": "Nintendo EAD"}},
					{"developer": false, "publisher": true, "company": {"name": "Nintendo"}}
				],
				"total_rating": 92.5,
				"platforms": [19, 24],
				"cover": {"image_id": "co1abc"},
				"screenshots": [{"image_id": "sc2def"}],
				"artworks": [{"image_id": "ar3ghi"}],
				"multiplayer_modes": [{"offlinemax": 2}]
			}]`))

		case strings.HasPrefix(r.URL.Path, "/images/"):
			mediaCalls.Add(1)
			if r.Header.Get("Authorization") != "" || r.Header.Get("Client-ID") != "" {
				mediaSawAuth.Store(true)
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpgBytes)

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
	cfg.IGDB.BaseURL = srv.URL + "/v4"
	cfg.IGDB.AuthURL = srv.URL + "/oauth2/token"
	cfg.IGDB.ImageBaseURL = srv.URL + "/images"
	cfg.IGDB.ClientID = "twitch-client-id"
	cfg.IGDB.ClientSecret = "SuperSecretTwitchKey"

	rootCtx, cancel := context.WithCancel(context.Background())
	sched := upstream.NewScheduler(rootCtx, 2, 180, nil, nil)
	defer func() {
		cancel()
		sched.Wait()
	}()

	allowed := upstream.AppendURLHost([]string{"igdb.com", "twitch.tv"}, srv.URL)
	authClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowedDomains: allowed, AllowLoopback: true, DisableRedirects: true})
	apiClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowedDomains: allowed, AllowLoopback: true})
	mediaClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowedDomains: allowed, AllowLoopback: true})

	tm := igdb.NewTokenManager(cfg.IGDB.AuthURL, cfg.IGDB.ClientID, cfg.IGDB.ClientSecret, authClient)
	svc := igdb.NewService(cfg, store, cas, systems, tm, apiClient, mediaClient, allowed, true, sched, nil)

	// Simulate a Hasheous-only game that has igdb_id=1070 in SQLite but NO cached IGDB JSON yet!
	igdbID := int64(1070)
	gid, err := store.UpsertGame(context.Background(), storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World",
		IGDBID:         &igdbID,
		Source:         "hasheous",
	})
	if err != nil {
		t.Fatal(err)
	}
	game, err := store.GetGameByID(context.Background(), gid)
	if err != nil {
		t.Fatal(err)
	}

	// Cold FetchMedia triggers on-demand /v4/games lookup (401 -> token refresh -> 200) and downloads cover!
	asset, err := svc.FetchMedia(context.Background(), game, "covers", upstream.PriorityHigh)
	if err != nil {
		t.Fatalf("FetchMedia failed: %v", err)
	}
	if asset == nil || asset.Blob == nil || asset.MediaType != "box-2D" {
		t.Fatalf("unexpected media asset: %+v", asset)
	}
	if mediaSawAuth.Load() {
		t.Fatal("IGDB CDN media request leaked Authorization or Client-ID header!")
	}
	if tokenCalls.Load() != 2 {
		t.Fatalf("expected 2 token calls (initial + 401 retry), got %d", tokenCalls.Load())
	}

	// Verify IGDB enriched the canonical game record as a side effect.
	updated, _ := store.GetGameByID(context.Background(), gid)
	if updated.Developer != "Nintendo EAD" || updated.Publisher != "Nintendo" || updated.ReleaseDate != "1990-11-21" || updated.Players != "1-2" {
		t.Fatalf("unexpected enriched game fields: %+v", updated)
	}
	if updated.Rating == nil || *updated.Rating < 0.92 || *updated.Rating > 0.93 {
		t.Fatalf("expected normalized rating ~0.925, got %v", updated.Rating)
	}

	// Title fallback skips systems with igdb_platform_id == 0 (e.g. pico8) cleanly without network call.
	beforeGames := gameCalls.Load()
	gSkip, _, err := svc.LookupGame(context.Background(), storage.LookupQuery{SystemSlug: "pico8", RomFilename: "Celeste.p8"}, nil, upstream.PriorityHigh)
	if err != nil || gSkip != nil || gameCalls.Load() != beforeGames {
		t.Fatalf("expected pico8 (igdb_platform_id=0) title fallback to skip upstream, got g=%v err=%v calls=%d->%d", gSkip, err, beforeGames, gameCalls.Load())
	}
}

func TestIGDBTitleSearchRanking(t *testing.T) {
	var seenQueries []string
	var mode string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok_rank","expires_in":3600,"token_type":"bearer"}`))
		case "/v4/games":
			b, _ := io.ReadAll(r.Body)
			seenQueries = append(seenQueries, string(b))
			w.Header().Set("Content-Type", "application/json")
			switch mode {
			case "variant_vs_main":
				_, _ = w.Write([]byte(`[
					{"id": 393025, "name": "Final Fantasy VII", "version_parent": 427, "game_type": {"id": 0, "type": "Main Game"}, "platforms": [7], "cover": {"image_id": "co1"}, "total_rating_count": 2},
					{"id": 427, "name": "Final Fantasy VII", "game_type": {"id": 0, "type": "Main Game"}, "platforms": [7], "cover": {"image_id": "co2"}, "screenshots": [{"image_id": "sc1"}], "total_rating_count": 2500, "rating_count": 1800, "total_rating": 91.2}
				]`))
			case "ff7_expanded_vs_jp_main":
				_, _ = w.Write([]byte(`[
					{"id": 393025, "name": "Final Fantasy VII JP Test", "game_type": {"id": 0, "type": "Main Game"}, "platforms": [7], "cover": {"image_id": "cobny6"}, "total_rating_count": 11, "rating_count": 11, "total_rating": 89.69},
					{"id": 427, "name": "Final Fantasy VII JP Test", "game_type": {"id": 10, "type": "Expanded Game"}, "platforms": [7], "cover": {"image_id": "co2"}, "screenshots": [{"image_id": "sc1"}], "total_rating_count": 1643, "rating_count": 1200, "total_rating": 90.1}
				]`))
			case "official_vs_mod":
				_, _ = w.Write([]byte(`[
					{"id": 200, "name": "Resident Evil", "game_type": {"id": 5, "type": "Mod"}, "platforms": [7], "cover": {"image_id": "co1"}, "screenshots": [{"image_id": "sc1"}], "total_rating_count": 900},
					{"id": 100, "name": "Resident Evil", "game_type": {"id": 0, "type": "Main Game"}, "platforms": [7], "cover": {"image_id": "co2"}, "total_rating_count": 100}
				]`))
			case "name_vs_alt":
				_, _ = w.Write([]byte(`[
					{"id": 10, "name": "Other Title", "alternative_names": [{"name": "Xenogears"}], "game_type": {"id": 0, "type": "Main Game"}, "platforms": [7], "cover": {"image_id": "co1"}, "screenshots": [{"image_id": "sc1"}], "total_rating_count": 9999},
					{"id": 999, "name": "Xenogears", "game_type": {"id": 0, "type": "Main Game"}, "platforms": [7], "total_rating_count": 5}
				]`))
			case "tie_break_id":
				_, _ = w.Write([]byte(`[
					{"id": 500, "name": "Vagrant Story", "game_type": {"id": 0, "type": "Main Game"}, "platforms": [7], "cover": {"image_id": "co1"}, "total_rating_count": 50, "rating_count": 50, "total_rating": 88.0},
					{"id": 300, "name": "Vagrant Story", "game_type": {"id": 0, "type": "Main Game"}, "platforms": [7], "cover": {"image_id": "co2"}, "total_rating_count": 50, "rating_count": 50, "total_rating": 88.0}
				]`))
			}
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
	cfg.IGDB.BaseURL = srv.URL + "/v4"
	cfg.IGDB.AuthURL = srv.URL + "/oauth2/token"
	cfg.IGDB.ImageBaseURL = srv.URL + "/images"
	cfg.IGDB.ClientID = "cid"
	cfg.IGDB.ClientSecret = "csec"

	rootCtx, cancel := context.WithCancel(context.Background())
	sched := upstream.NewScheduler(rootCtx, 2, 600, nil, nil)
	defer func() {
		cancel()
		sched.Wait()
	}()

	allowed := upstream.AppendURLHost([]string{"igdb.com", "twitch.tv"}, srv.URL)
	authClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowedDomains: allowed, AllowLoopback: true, DisableRedirects: true})
	apiClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowedDomains: allowed, AllowLoopback: true})
	tm := igdb.NewTokenManager(cfg.IGDB.AuthURL, cfg.IGDB.ClientID, cfg.IGDB.ClientSecret, authClient)
	svc := igdb.NewService(cfg, store, cas, systems, tm, apiClient, apiClient, allowed, true, sched, nil)

	cases := []struct {
		mode   string
		title  string
		wantID int64
	}{
		{"variant_vs_main", "Final Fantasy VII.chd", 427},
		{"ff7_expanded_vs_jp_main", "Final Fantasy VII JP Test.chd", 427},
		{"official_vs_mod", "Resident Evil.chd", 100},
		{"name_vs_alt", "Xenogears.chd", 999},
		{"tie_break_id", "Vagrant Story.chd", 300},
	}

	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			mode = tc.mode
			g, _, err := svc.LookupGame(context.Background(), storage.LookupQuery{
				SystemSlug:  "psx",
				RomFilename: tc.title,
			}, nil, upstream.PriorityHigh)
			if err != nil {
				t.Fatalf("LookupGame(%s) failed: %v", tc.mode, err)
			}
			if g == nil || g.IGDBID == nil || *g.IGDBID != tc.wantID {
				t.Fatalf("LookupGame(%s) picked %+v, want igdb_id=%d", tc.mode, g, tc.wantID)
			}
		})
	}

	if len(seenQueries) == 0 || !strings.Contains(seenQueries[0], "version_parent") || !strings.Contains(seenQueries[0], "limit 10;") {
		t.Fatalf("expected updated Apicalypse fields and limit 10, got %v", seenQueries)
	}
}
