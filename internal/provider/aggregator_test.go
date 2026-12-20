package provider_test

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider"
	"github.com/ianperez/retrocache/internal/provider/hasheous"
	"github.com/ianperez/retrocache/internal/provider/igdb"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/provider/steamgriddb"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

func makePNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 10, G: 200, B: 80, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeJPG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 200, G: 20, B: 20, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAggregatorSequentialProvidersAndQuotaFallback(t *testing.T) {
	pngBytes := makePNG(t)
	jpgBytes := makeJPG(t)
	var ssCalls, hashCalls, igdbCalls, igdbCoverCalls, sgdbHeroCalls atomic.Int32

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/ss/jeuInfos.php":
			ssCalls.Add(1)
			// Simulate ScreenScraper daily quota exceeded (430)
			w.WriteHeader(430)

		case r.URL.Path == "/hasheous/api/v1/Lookup/ByHash":
			hashCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": 337,
				"name": "Super Mario World",
				"signatures": {
					"NoIntros": [{
						"game": {"name": "Super Mario World", "year": "1991", "publisher": "Nintendo", "system": "Nintendo - Super Nintendo Entertainment System"},
						"rom": {"name": "Super Mario World (USA).sfc", "size": 524288, "crc": "b19ed489", "md5": "cdd3c8c37322978ca8669b34bc89c804", "sha1": "6b47bb75d16514b6a476aa0c73a683a2a4c18765"}
					}]
				},
				"metadata": [
					{"source": "IGDB", "status": "Mapped", "immutableId": "1070"},
					{"source": "SteamGridDb", "status": "Mapped", "immutableId": "36886"}
				]
			}`))

		case r.URL.Path == "/twitch/oauth2/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"live-tok","expires_in":3600,"token_type":"bearer"}`))

		case r.URL.Path == "/igdb/v4/games":
			igdbCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{
				"id": 1070,
				"name": "Super Mario World",
				"summary": "IGDB rich description for SMW.",
				"first_release_date": 659145600,
				"involved_companies": [{"developer": true, "publisher": true, "company": {"name": "Nintendo"}}],
				"genres": [{"name": "Platform"}],
				"total_rating": 93.0,
				"platforms": [19],
				"cover": {"image_id": "co1smw"}
			}]`))

		case r.URL.Path == "/igdb/images/t_cover_big/co1smw.jpg":
			igdbCoverCalls.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpgBytes)

		case r.URL.Path == "/sgdb/api/v2/heroes/game/36886":
			sgdbHeroCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"success":true,"data":[{"id":99,"score":42,"mime":"image/png","url":"%s/sgdb/cdn/hero.png"}]}`, srvURL)

		case r.URL.Path == "/sgdb/cdn/hero.png":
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
	flusher := storage.NewHitFlusher(store, nil)

	cfg := config.Default()
	cfg.ScreenScraper.BaseURL = srv.URL + "/ss"
	cfg.ScreenScraper.DevID = "dev"
	cfg.ScreenScraper.DevPassword = "pass"
	cfg.Hasheous.BaseURL = srv.URL + "/hasheous"
	cfg.IGDB.BaseURL = srv.URL + "/igdb/v4"
	cfg.IGDB.AuthURL = srv.URL + "/twitch/oauth2/token"
	cfg.IGDB.ImageBaseURL = srv.URL + "/igdb/images"
	cfg.IGDB.ClientID = "cid"
	cfg.IGDB.ClientSecret = "csec"
	cfg.SteamGridDB.BaseURL = srv.URL + "/sgdb/api/v2"
	cfg.SteamGridDB.APIKey = "sgdb-key"

	rootCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	quota := upstream.NewQuotaGuard(rootCtx, "screenscraper", store, 2, 20, nil, nil)
	ssSched := upstream.NewScheduler(rootCtx, 2, 120, quota, nil)
	hashSched := upstream.NewScheduler(rootCtx, 2, 120, nil, nil)
	igdbSched := upstream.NewScheduler(rootCtx, 2, 120, nil, nil)
	sgdbSched := upstream.NewScheduler(rootCtx, 2, 120, nil, nil)
	defer func() {
		cancel()
		ssSched.Wait()
		hashSched.Wait()
		igdbSched.Wait()
		sgdbSched.Wait()
	}()

	allowed := upstream.AppendURLHost([]string{"screenscraper.fr", "hasheous.org", "igdb.com", "twitch.tv", "steamgriddb.com"}, srv.URL)
	hc := upstream.NewHTTPClient(upstream.TransportOptions{AllowedDomains: allowed, AllowLoopback: true})
	authHC := upstream.NewHTTPClient(upstream.TransportOptions{AllowedDomains: allowed, AllowLoopback: true, DisableRedirects: true})

	ssSvc := screenscraper.NewService(cfg, store, cas, flusher, systems, screenscraper.NewClient(cfg, hc, quota, nil), ssSched, quota, nil)
	hashSvc := hasheous.NewService(cfg, store, systems, hc, hashSched, nil)
	igdbSvc := igdb.NewService(cfg, store, cas, systems, igdb.NewTokenManager(cfg.IGDB.AuthURL, cfg.IGDB.ClientID, cfg.IGDB.ClientSecret, authHC), hc, hc, allowed, true, igdbSched, nil)
	sgdbSvc := steamgriddb.NewService(cfg, store, cas, hc, hc, allowed, true, sgdbSched, nil)

	agg := provider.NewAggregator(cfg, store, cas, flusher, systems, ssSvc, hashSvc, igdbSvc, sgdbSvc, nil)

	// Test 1: Sequential ?providers=hasheous -> ?providers=hasheous,igdb MUST enrich with IGDB (not short-circuit)!
	q := storage.LookupQuery{SystemSlug: "snes", CRC32: "B19ED489"}
	g1, st1, err := agg.LookupGameV1(context.Background(), q, true, false, []string{"hasheous"})
	if err != nil || g1 == nil || st1 != "MISS" {
		t.Fatalf("step 1 hasheous lookup failed: g=%v st=%s err=%v", g1, st1, err)
	}
	if g1.IGDBID == nil || *g1.IGDBID != 1070 || g1.Description != "" {
		t.Fatalf("expected hasheous IDs without IGDB description yet, got %+v", g1)
	}

	g2, st2, err := agg.LookupGameV1(context.Background(), q, true, false, []string{"hasheous", "igdb"})
	if err != nil || g2 == nil || st2 != "MISS" {
		t.Fatalf("step 2 hasheous,igdb lookup failed: g=%v st=%s err=%v", g2, st2, err)
	}
	if g2.Description != "IGDB rich description for SMW." || igdbCalls.Load() != 1 || hashCalls.Load() != 1 {
		t.Fatalf("expected IGDB enrichment without re-calling Hasheous: desc=%q igdbCalls=%d hashCalls=%d", g2.Description, igdbCalls.Load(), hashCalls.Load())
	}

	// Test 2: Cold media fetch via ServeGameMediaV1 -> IGDB cover (box-2D) & SteamGridDB hero (fanart)!
	recCover := httptest.NewRecorder()
	reqCover := httptest.NewRequest(http.MethodGet, "/v1/games/1/media/covers", nil)
	agg.ServeGameMediaV1(recCover, reqCover, g2, "covers", "", true)
	if recCover.Code != http.StatusOK || recCover.Header().Get("X-RetroCache") != "MISS" || !bytes.Equal(recCover.Body.Bytes(), jpgBytes) {
		t.Fatalf("expected IGDB cover MISS, got code=%d hdr=%s len=%d", recCover.Code, recCover.Header().Get("X-RetroCache"), recCover.Body.Len())
	}

	// Repeat cover -> HIT + ETag 304!
	recCoverHit := httptest.NewRecorder()
	reqCoverHit := httptest.NewRequest(http.MethodGet, "/v1/games/1/media/covers", nil)
	reqCoverHit.Header.Set("If-None-Match", recCover.Header().Get("ETag"))
	agg.ServeGameMediaV1(recCoverHit, reqCoverHit, g2, "covers", "", true)
	if recCoverHit.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified on ETag match, got %d", recCoverHit.Code)
	}

	// ?refresh=true bypasses top-level cache lookup; immediate repeat hits refresh cooldown and serves HIT!
	recRefresh := httptest.NewRecorder()
	agg.ServeGameMediaV1(recRefresh, httptest.NewRequest(http.MethodGet, "/v1/games/1/media/covers?refresh=true", nil), g2, "covers", "", true)
	if recRefresh.Code != http.StatusOK || recRefresh.Header().Get("X-RetroCache") != "MISS" {
		t.Fatalf("expected ?refresh=true to bypass top-level cache: code=%d hdr=%q", recRefresh.Code, recRefresh.Header().Get("X-RetroCache"))
	}
	recCooldown := httptest.NewRecorder()
	agg.ServeGameMediaV1(recCooldown, httptest.NewRequest(http.MethodGet, "/v1/games/1/media/covers?refresh=true", nil), g2, "covers", "", true)
	if recCooldown.Code != http.StatusOK || recCooldown.Header().Get("X-RetroCache") != "HIT" || recCooldown.Header().Get("X-RetroCache-Refresh") != "COOLDOWN" || igdbCoverCalls.Load() != 1 {
		t.Fatalf("expected immediate repeat ?refresh=true to hit COOLDOWN: code=%d hdr=%q refreshHdr=%q calls=%d",
			recCooldown.Code, recCooldown.Header().Get("X-RetroCache"), recCooldown.Header().Get("X-RetroCache-Refresh"), igdbCoverCalls.Load())
	}

	// SteamGridDB hero (fanart) fallback (IGDB has no artworks for this mock -> falls through cleanly to SteamGridDB)!
	recHero := httptest.NewRecorder()
	reqHero := httptest.NewRequest(http.MethodGet, "/v1/games/1/media/fanart", nil)
	agg.ServeGameMediaV1(recHero, reqHero, g2, "fanart", "", true)
	if recHero.Code != http.StatusOK || recHero.Header().Get("X-RetroCache") != "MISS" || !bytes.Equal(recHero.Body.Bytes(), pngBytes) || sgdbHeroCalls.Load() != 1 {
		t.Fatalf("expected SteamGridDB fanart fallback, got code=%d hdr=%s calls=%d", recHero.Code, recHero.Header().Get("X-RetroCache"), sgdbHeroCalls.Load())
	}

	// Test 3: Default provider order when ScreenScraper returns 430 -> falls through automatically to Hasheous -> IGDB!
	q2 := storage.LookupQuery{SystemSlug: "snes", CRC32: "AAAABBBB"}
	// Force fresh lookup on a different CRC (mock Hasheous returns SMW) with default order (screenscraper first -> 430 -> fallback)
	g3, _, err := agg.LookupGameV1(context.Background(), q2, true, false, nil)
	if err != nil || g3 == nil {
		t.Fatalf("expected ScreenScraper 430 to fall through to Hasheous->IGDB, got g=%v err=%v", g3, err)
	}
	if ssCalls.Load() != 1 {
		t.Fatalf("expected 1 ScreenScraper attempt before fallback, got %d", ssCalls.Load())
	}

	// Test 4: ProviderStats reports all 4 providers.
	stats := agg.ProviderStats()
	for _, p := range []string{"screenscraper", "hasheous", "igdb", "steamgriddb"} {
		if _, ok := stats[p]; !ok {
			t.Fatalf("missing provider %q in ProviderStats", p)
		}
	}
	if !strings.Contains(stats["screenscraper"].Quota.BreakerReason, "daily_quota") {
		t.Fatalf("expected screenscraper breaker open after 430, got %+v", stats["screenscraper"].Quota)
	}
}
