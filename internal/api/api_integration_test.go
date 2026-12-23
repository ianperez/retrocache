package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ianperez/retrocache/internal/api"
	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

type mockScreenScraper struct {
	server           *httptest.Server
	jeuInfosCalls    atomic.Int32
	mediaCalls       atomic.Int32
	staticMediaCalls atomic.Int32
	userInfoCalls    atomic.Int32
	forceStatus      atomic.Int32
	pngBytes         []byte
	mp4Bytes         []byte
	pdfBytes         []byte
}

func newMockScreenScraper(t *testing.T) *mockScreenScraper {
	t.Helper()
	m := &mockScreenScraper{
		pngBytes: append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("P"), 1024)...),
		mp4Bytes: append([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}, bytes.Repeat([]byte("V"), 2048)...),
		pdfBytes: append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("M"), 512)...),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api2/ssuserInfos.php", func(w http.ResponseWriter, r *http.Request) {
		m.userInfoCalls.Add(1)
		if st := int(m.forceStatus.Load()); st != 0 {
			http.Error(w, "forced error", st)
			return
		}
		if strings.EqualFold(r.URL.Query().Get("output"), "xml") {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><Data><header><success>true</success></header><response><serveurs><apiacces>1</apiacces></serveurs><ssuser><id>testuser</id><maxthreads>2</maxthreads><requeststoday>12</requeststoday><maxrequestsperday>20000</maxrequestsperday></ssuser></response></Data>`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"header":{"success":"true"},"response":{"serveurs":{"apiacces":"1"},"ssuser":{"id":"testuser","maxthreads":"2","requeststoday":"12","maxrequestsperday":"20000"}}}`))
	})

	mux.HandleFunc("/api2/jeuInfos.php", func(w http.ResponseWriter, r *http.Request) {
		m.jeuInfosCalls.Add(1)
		if st := int(m.forceStatus.Load()); st != 0 {
			http.Error(w, "forced error", st)
			return
		}
		q := r.URL.Query()
		if q.Get("crc") == "DEADBEEF" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("Erreur : Rom/Jeu non trouvée !"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Intentionally embed PHP escaped slashes + secret credentials to verify scrubbing!
		body := fmt.Sprintf(`{
			"header":{"APIversion":"2.0","success":"true"},
			"response":{
				"serveurs":{"apiacces":"1"},
				"ssuser":{"id":"testuser","maxthreads":"2","requeststoday":"13","maxrequestsperday":"20000"},
				"jeu":{
					"id":"777",
					"systeme":{"id":"4","text":"SNES"},
					"noms":[{"region":"us","text":"Super Metroid"},{"region":"jp","text":"Super Metroid JP"}],
					"synopsis":[{"langue":"en","text":"Samus returns to Zebes."}],
					"dates":[{"region":"us","text":"1994-04-18"}],
					"developpeur":{"id":"1","text":"Nintendo R&D1"},
					"editeur":{"id":"1","text":"Nintendo"},
					"genres":[{"id":"1","noms":[{"langue":"en","text":"Action"}]}],
					"joueurs":{"text":"1"},
					"note":{"text":"19"},
					"medias":[
						{"type":"box-2D","region":"us","url":"https:\/\/neoclone.screenscraper.fr\/api2\/mediaJeu.php?devid=dev1&devpassword=TopSecretDevPass&ssid=user1&sspassword=TopSecretUserPass&systemeid=4&jeuid=777&media=box-2D(us)"},
						{"type":"video","region":"wor","url":"https:\/\/neoclone.screenscraper.fr\/api2\/mediaVideoJeu.php?devid=dev1&devpassword=TopSecretDevPass&systemeid=4&jeuid=777&media=video"},
						{"type":"manuel","region":"us","url":"https:\/\/neoclone.screenscraper.fr\/api2\/mediaJeu.php?devid=dev1&devpassword=TopSecretDevPass&systemeid=4&jeuid=777&media=manuel(us)"}
					],
					"roms":[
						{"id":"1","romfilename":"Super Metroid (USA).sfc","romsize":"3145728","crc":"D63ED5F8","md5":"21f3e98df4780ee1c667b84e57d88675","sha1":"da957f0d63d14cb441d215462904c4fa8519c613"}
					]
				}
			}
		}`)
		_, _ = w.Write([]byte(body))
	})

	mux.HandleFunc("/api2/mediaJeu.php", func(w http.ResponseWriter, r *http.Request) {
		m.mediaCalls.Add(1)
		if st := int(m.forceStatus.Load()); st != 0 {
			http.Error(w, "forced error", st)
			return
		}
		media := r.URL.Query().Get("media")
		if strings.HasPrefix(media, "missing") {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("NOMEDIA"))
			return
		}
		if strings.HasPrefix(media, "manuel") {
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(m.pdfBytes)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(m.pngBytes)
	})

	mux.HandleFunc("/api2/mediaVideoJeu.php", func(w http.ResponseWriter, r *http.Request) {
		m.mediaCalls.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(m.mp4Bytes)
	})

	mux.HandleFunc("/medias/", func(w http.ResponseWriter, r *http.Request) {
		m.staticMediaCalls.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(m.pngBytes)
	})

	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func newTestStack(t *testing.T, mock *mockScreenScraper) (*httptest.Server, *storage.Store, *storage.MediaCAS, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(dir, "retrocache.db")
	cfg.Storage.MediaDir = filepath.Join(dir, "media")
	cfg.Server.APIKey = "admin-secret-key"
	cfg.ScreenScraper.BaseURL = mock.server.URL + "/api2"
	cfg.ScreenScraper.MediaBaseURL = mock.server.URL
	cfg.ScreenScraper.DevID = "dev1"
	cfg.ScreenScraper.DevPassword = "TopSecretDevPass"
	cfg.ScreenScraper.SSID = "user1"
	cfg.ScreenScraper.SSPassword = "TopSecretUserPass"
	cfg.ScreenScraper.MaxThreads = 2
	cfg.ScreenScraper.MaxRPM = 6000
	cfg.ScreenScraper.AdvertiseMaxThreads = 12

	sysReg, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("load systems: %v", err)
	}
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	store, err := storage.Open(rootCtx, cfg.Storage.DBPath, sysReg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cas, err := storage.NewMediaCAS(store, cfg.Storage.MediaDir, nil)
	if err != nil {
		t.Fatalf("new cas: %v", err)
	}
	flusher := storage.NewHitFlusher(store, nil)
	var sched *upstream.Scheduler
	quota := upstream.NewQuotaGuard(rootCtx, "screenscraper", store, cfg.ScreenScraper.MaxThreads, cfg.ScreenScraper.DailyQuotaReservePct, func(n int) {
		if sched != nil {
			sched.SetMaxThreads(n)
		}
	}, nil)
	sched = upstream.NewScheduler(rootCtx, cfg.ScreenScraper.MaxThreads, cfg.ScreenScraper.MaxRPM, quota, nil)
	httpClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowLoopback: true})
	ssClient := screenscraper.NewClient(cfg, httpClient, quota, nil)
	ssService := screenscraper.NewService(cfg, store, cas, flusher, sysReg, ssClient, sched, quota, nil)
	agg := provider.NewAggregator(cfg, store, cas, flusher, sysReg, ssService, nil, nil, nil, nil)
	apiSrv := api.NewServer(cfg, store, cas, flusher, sysReg, ssService, agg, quota, nil)
	ts := httptest.NewServer(apiSrv.Handler())

	t.Cleanup(func() {
		ts.Close()
		cancelRoot()
		sched.Wait()
		_ = store.Close()
	})
	return ts, store, cas, cfg
}

func TestEndToEndScreenScraperProxyAndUnifiedAPI(t *testing.T) {
	mock := newMockScreenScraper(t)
	ts, store, _, _ := newTestStack(t, mock)

	// 1. ssuserInfos.php advertises boosted maxthreads (12) in both JSON & XML.
	resp, err := http.Get(ts.URL + "/api2/ssuserInfos.php?output=json")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("X-RetroCache") != "MISS" || !strings.Contains(string(body), `"maxthreads":"12"`) {
		t.Fatalf("unexpected ssuserInfos response: status=%s body=%s", resp.Header.Get("X-RetroCache"), string(body))
	}
	// Second call is HIT with 0 new upstream calls.
	resp, _ = http.Get(ts.URL + "/api2/ssuserInfos.php?output=json")
	resp.Body.Close()
	if resp.Header.Get("X-RetroCache") != "HIT" || mock.userInfoCalls.Load() != 1 {
		t.Fatalf("expected ssuserInfos HIT, calls=%d", mock.userInfoCalls.Load())
	}

	// 2. jeuInfos.php cold MISS -> exact HIT -> cross-hash ALIAS HIT -> cross-format XML ALIAS HIT!
	resp, err = http.Get(ts.URL + "/api2/jeuInfos.php?systemeid=4&crc=d63ed5f8&output=json")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-RetroCache") != "MISS" {
		t.Fatalf("expected cold MISS 200, got %d %s", resp.StatusCode, resp.Header.Get("X-RetroCache"))
	}
	// Verify credentials were scrubbed and media URLs rewritten to proxy host!
	if strings.Contains(string(body), "TopSecretDevPass") || strings.Contains(string(body), "TopSecretUserPass") {
		t.Fatalf("secret leaked in response body: %s", string(body))
	}
	if !strings.Contains(string(body), ts.URL+"/api2/mediaJeu.php") && !strings.Contains(string(body), strings.ReplaceAll(ts.URL, "/", `\/`)+`\/api2\/mediaJeu.php`) {
		t.Fatalf("expected rewritten proxy media URL in jeuInfos body: %s", string(body))
	}

	// Exact repeat -> HIT (still 1 upstream call).
	resp, _ = http.Get(ts.URL + "/api2/jeuInfos.php?systemeid=4&crc=D63ED5F8&output=json")
	resp.Body.Close()
	if resp.Header.Get("X-RetroCache") != "HIT" || mock.jeuInfosCalls.Load() != 1 {
		t.Fatalf("expected exact HIT, got %s calls=%d", resp.Header.Get("X-RetroCache"), mock.jeuInfosCalls.Load())
	}

	// Different hash (MD5 from roms[]) -> HIT-ALIAS with 0 upstream calls!
	resp, _ = http.Get(ts.URL + "/api2/jeuInfos.php?systemeid=4&md5=21f3e98df4780ee1c667b84e57d88675&output=json")
	resp.Body.Close()
	if resp.Header.Get("X-RetroCache") != "HIT-ALIAS" || mock.jeuInfosCalls.Load() != 1 {
		t.Fatalf("expected HIT-ALIAS by MD5, got %s calls=%d", resp.Header.Get("X-RetroCache"), mock.jeuInfosCalls.Load())
	}

	// Omitted output defaults to XML -> cross-format conversion from cached raw JSON preserving media URLs!
	resp, _ = http.Get(ts.URL + "/api2/jeuInfos.php?systemeid=4&sha1=da957f0d63d14cb441d215462904c4fa8519c613")
	xmlBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("X-RetroCache") != "HIT-ALIAS" || !strings.Contains(string(xmlBody), "mediaJeu.php") || mock.jeuInfosCalls.Load() != 1 {
		t.Fatalf("expected cross-format XML HIT-ALIAS with media URLs, got %s calls=%d body=%s", resp.Header.Get("X-RetroCache"), mock.jeuInfosCalls.Load(), string(xmlBody))
	}

	// Unsupported output=ini returns 400.
	resp, _ = http.Get(ts.URL + "/api2/jeuInfos.php?systemeid=4&crc=D63ED5F8&output=ini")
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for output=ini, got %d", resp.StatusCode)
	}

	// 3. Negative cache on 404 (plain text preserved).
	resp, _ = http.Get(ts.URL + "/api2/jeuInfos.php?systemeid=4&crc=DEADBEEF&output=json")
	resp.Body.Close()
	if resp.StatusCode != 404 || resp.Header.Get("X-RetroCache") != "MISS" {
		t.Fatalf("expected 404 MISS, got %d %s", resp.StatusCode, resp.Header.Get("X-RetroCache"))
	}
	callsAfter404 := mock.jeuInfosCalls.Load()
	resp, _ = http.Get(ts.URL + "/api2/jeuInfos.php?systemeid=4&crc=DEADBEEF&output=json")
	resp.Body.Close()
	if resp.StatusCode != 404 || resp.Header.Get("X-RetroCache") != "NEGATIVE-HIT" || mock.jeuInfosCalls.Load() != callsAfter404 {
		t.Fatalf("expected 404 NEGATIVE-HIT, got %d %s", resp.StatusCode, resp.Header.Get("X-RetroCache"))
	}

	// 4. Media CAS: image MISS -> HIT -> ETag 304 -> CRCOK; video Range 206; NOMEDIA -> 404 negative cache; static /medias/*.
	resp, _ = http.Get(ts.URL + "/api2/mediaJeu.php?systemeid=4&jeuid=777&media=box-2D(us)")
	imgData, _ := io.ReadAll(resp.Body)
	etag := resp.Header.Get("ETag")
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-RetroCache") != "MISS" || !bytes.Equal(imgData, mock.pngBytes) {
		t.Fatalf("mediaJeu MISS failed: status=%d cache=%s len=%d", resp.StatusCode, resp.Header.Get("X-RetroCache"), len(imgData))
	}

	// If-None-Match -> 304 Not Modified with 0 upstream calls.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api2/mediaJeu.php?systemeid=4&jeuid=777&media=box-2D(us)", nil)
	req.Header.Set("If-None-Match", etag)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified || mock.mediaCalls.Load() != 1 {
		t.Fatalf("expected 304 Not Modified, got %d calls=%d", resp.StatusCode, mock.mediaCalls.Load())
	}

	// Video Range 206 Partial Content!
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/api2/mediaVideoJeu.php?systemeid=4&jeuid=777&media=video", nil)
	req.Header.Set("Range", "bytes=0-15")
	resp, _ = http.DefaultClient.Do(req)
	partial, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || len(partial) != 16 || !bytes.Equal(partial, mock.mp4Bytes[:16]) {
		t.Fatalf("expected 206 Partial Content (16 bytes), got status=%d len=%d", resp.StatusCode, len(partial))
	}

	// NOMEDIA on HTTP 200 -> cached as 404.
	resp, _ = http.Get(ts.URL + "/api2/mediaJeu.php?systemeid=4&jeuid=777&media=missing(us)")
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("expected 404 for NOMEDIA, got %d", resp.StatusCode)
	}
	resp, _ = http.Get(ts.URL + "/api2/mediaJeu.php?systemeid=4&jeuid=777&media=missing(us)")
	resp.Body.Close()
	if resp.StatusCode != 404 || resp.Header.Get("X-RetroCache") != "NEGATIVE-HIT" {
		t.Fatalf("expected NEGATIVE-HIT for NOMEDIA repeat, got %d %s", resp.StatusCode, resp.Header.Get("X-RetroCache"))
	}

	// Static /medias/* route caches cleanly.
	resp, _ = http.Get(ts.URL + "/medias/systemes/snes/wheel.png")
	resp.Body.Close()
	resp, _ = http.Get(ts.URL + "/medias/systemes/snes/wheel.png")
	resp.Body.Close()
	if resp.Header.Get("X-RetroCache") != "HIT" || mock.staticMediaCalls.Load() != 1 {
		t.Fatalf("expected /medias/* HIT, got %s calls=%d", resp.Header.Get("X-RetroCache"), mock.staticMediaCalls.Load())
	}

	// 5. Unified /v1/* REST API: lookup, batch, FTS5 search, ES-DE media aliases & cold on-demand fetch!
	resp, _ = http.Get(ts.URL + "/v1/games/lookup?system=snes&crc32=D63ED5F8")
	var detail api.GameDetailResponse
	_ = json.NewDecoder(resp.Body).Decode(&detail)
	gameETag := resp.Header.Get("ETag")
	resp.Body.Close()
	if resp.StatusCode != 200 || detail.CanonicalTitle != "Super Metroid" || len(detail.Media) < 2 {
		t.Fatalf("unexpected /v1/games/lookup: status=%d detail=%+v", resp.StatusCode, detail)
	}
	// Verify ES-DE alias annotation ("covers" for "box-2D").
	foundCovers := false
	for _, m := range detail.Media {
		if m.MediaType == "box-2D" && m.ESDEAlias == "covers" {
			foundCovers = true
		}
	}
	if !foundCovers {
		t.Fatalf("expected ES-DE alias 'covers' in /v1/games detail media: %+v", detail.Media)
	}

	// /v1/games/{id} ETag -> 304 Not Modified.
	req, _ = http.NewRequest(http.MethodGet, fmt.Sprintf("%s/v1/games/%d", ts.URL, detail.ID), nil)
	req.Header.Set("If-None-Match", gameETag)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 on /v1/games/{id} ETag match, got %d", resp.StatusCode)
	}

	// /v1/games/{id}/media/covers (ES-DE alias) -> serves cached box-2D!
	resp, _ = http.Get(fmt.Sprintf("%s/v1/games/%d/media/covers", ts.URL, detail.ID))
	coverBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-RetroCache") != "HIT" || !bytes.Equal(coverBytes, mock.pngBytes) {
		t.Fatalf("expected ES-DE alias /media/covers HIT, got %d %s", resp.StatusCode, resp.Header.Get("X-RetroCache"))
	}

	// /v1/games/{id}/media/manuals (ES-DE alias for cold PDF manual -> on-demand fetch!).
	resp, _ = http.Get(fmt.Sprintf("%s/v1/games/%d/media/manuals", ts.URL, detail.ID))
	pdfBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(pdfBytes, mock.pdfBytes) {
		t.Fatalf("expected on-demand PDF manual fetch via ES-DE alias, got status=%d len=%d", resp.StatusCode, len(pdfBytes))
	}

	// POST /v1/games/lookup/batch (mixed hit + miss, fetch=false default).
	batchReq := `{"items":[{"system":"snes","crc32":"D63ED5F8"},{"system":"snes","crc32":"00000000"}]}`
	resp, _ = http.Post(ts.URL+"/v1/games/lookup/batch", "application/json", strings.NewReader(batchReq))
	var batchResp struct {
		Results []struct {
			Status string `json:"status"`
		} `json:"results"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&batchResp)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(batchResp.Results) != 2 || batchResp.Results[0].Status != "hit" || batchResp.Results[1].Status != "miss" {
		t.Fatalf("unexpected batch response: status=%d body=%+v", resp.StatusCode, batchResp)
	}

	// GET /v1/games/search with punctuation.
	resp, _ = http.Get(ts.URL + "/v1/games/search?q=Super+Metroid+-+Zebes&system=snes")
	var searchResp struct {
		Items []storage.Game `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&searchResp)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(searchResp.Items) != 1 || searchResp.Items[0].CanonicalTitle != "Super Metroid" {
		t.Fatalf("unexpected FTS search response: status=%d items=%+v", resp.StatusCode, searchResp.Items)
	}

	// 6. Quota 430 circuit breaker -> synthetic fallback for pre-warmed game!
	_, err = store.UpsertGame(context.Background(), storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Prewarmed Classic",
		Description:    "Seeded from open dump.",
		ReleaseDate:    "1992-01-01",
		Source:         "launchbox",
		RomHashes:      []storage.RomHash{{CRC32: "AAAABBBB", Source: "libretro"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mock.forceStatus.Store(430)
	// Trigger 430 on an unknown game to trip the daily circuit breaker.
	resp, _ = http.Get(ts.URL + "/api2/jeuInfos.php?systemeid=4&crc=99998888&output=json")
	resp.Body.Close()
	if resp.StatusCode != 430 {
		t.Fatalf("expected 430 from mock, got %d", resp.StatusCode)
	}
	// Now query the pre-warmed game -> circuit breaker is open, so RetroCache synthesizes jeuInfos!
	resp, _ = http.Get(ts.URL + "/api2/jeuInfos.php?systemeid=4&crc=AAAABBBB&output=json")
	synthBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-RetroCache") != "SYNTHETIC" || !strings.Contains(string(synthBody), "Prewarmed Classic") {
		t.Fatalf("expected SYNTHETIC fallback on 430 breaker, got %d %s body=%s", resp.StatusCode, resp.Header.Get("X-RetroCache"), string(synthBody))
	}

	// 7. Admin auth guard: 401 without key, 200 with valid X-API-Key.
	resp, _ = http.Post(ts.URL+"/v1/admin/sweep", "application/json", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /v1/admin/sweep, got %d", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/v1/admin/sweep", nil)
	req.Header.Set("X-API-Key", "admin-secret-key")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on authenticated /v1/admin/sweep, got %d", resp.StatusCode)
	}

	// 8. Verify health & stats endpoints return 200.
	for _, ep := range []string{"/v1/health", "/v1/stats", "/v1/systems"} {
		resp, err = http.Get(ts.URL + ep)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("endpoint %s failed: err=%v status=%v", ep, err, resp)
		}
		resp.Body.Close()
	}
}
