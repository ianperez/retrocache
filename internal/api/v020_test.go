package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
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

func TestListGamesBrowsePaginationIndexesAndCORSDelete(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "retrocache.db")
	cfg.Storage.MediaDir = filepath.Join(tmp, "media")
	cfg.Server.CORSAllowedOrigins = []string{"https://retroshelf.local"}
	cfg.Server.UIEnabled = true

	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	store, err := storage.Open(rootCtx, cfg.Storage.DBPath, systems)
	if err != nil {
		cancelRoot()
		t.Fatalf("storage.Open: %v", err)
	}
	cas, err := storage.NewMediaCAS(store, cfg.Storage.MediaDir, logger)
	if err != nil {
		_ = store.Close()
		cancelRoot()
		t.Fatalf("NewMediaCAS: %v", err)
	}
	flusher := storage.NewHitFlusher(store, logger)
	quota := upstream.NewQuotaGuard(rootCtx, "screenscraper", store, 2, 20, nil, logger)
	sched := upstream.NewScheduler(rootCtx, 2, 600, quota, logger)
	ssClient := screenscraper.NewClient(cfg, upstream.NewHTTPClient(upstream.TransportOptions{AllowLoopback: true}), sched, quota, logger)
	ssSvc := screenscraper.NewService(cfg, store, cas, flusher, systems, ssClient, sched, quota, logger)
	agg := provider.NewAggregator(cfg, store, cas, flusher, systems, ssSvc, nil, nil, nil, logger)
	defer func() {
		cancelRoot()
		sched.Wait()
		_ = store.Close()
	}()

	srv := api.NewServer(cfg, store, cas, flusher, systems, ssSvc, quota, logger)
	srv.SetAggregator(agg)
	srv.SetVersion("0.2.0-test")
	h := srv.Handler()

	// 1. Empty catalog returns "items": [] (not null).
	recEmpty := httptest.NewRecorder()
	h.ServeHTTP(recEmpty, httptest.NewRequest(http.MethodGet, "/v1/games", nil))
	if recEmpty.Code != http.StatusOK {
		t.Fatalf("GET /v1/games empty status = %d, want 200", recEmpty.Code)
	}
	if strings.Contains(recEmpty.Body.String(), `"items":null`) {
		t.Fatalf("expected empty array, got: %s", recEmpty.Body.String())
	}

	// 2. Seed 4 games across snes & nes and verify case-insensitive alphabetical pagination + filtering.
	seed := []struct {
		sys   string
		title string
	}{
		{"snes", "Zelda: A Link to the Past"},
		{"snes", "chrono trigger"},
		{"snes", "Super Mario World"},
		{"nes", "Metroid"},
	}
	var chronoID int64
	for _, item := range seed {
		gID, err := store.UpsertGame(rootCtx, storage.UpsertGameInput{
			SystemSlug:     item.sys,
			CanonicalTitle: item.title,
			Source:         "launchbox",
		})
		if err != nil {
			t.Fatalf("UpsertGame %q: %v", item.title, err)
		}
		if item.title == "chrono trigger" {
			chronoID = gID
		}
	}

	// Page 1 of snes (limit=2): chrono trigger, Super Mario World, has_more=true.
	recP1 := httptest.NewRecorder()
	h.ServeHTTP(recP1, httptest.NewRequest(http.MethodGet, "/v1/games?system=snes&limit=2&offset=0", nil))
	if recP1.Code != http.StatusOK {
		t.Fatalf("page 1 status = %d", recP1.Code)
	}
	var p1 struct {
		Items   []storage.Game `json:"items"`
		HasMore bool           `json:"has_more"`
	}
	if err := json.Unmarshal(recP1.Body.Bytes(), &p1); err != nil {
		t.Fatalf("decode page 1: %v", err)
	}
	if len(p1.Items) != 2 || !p1.HasMore || p1.Items[0].CanonicalTitle != "chrono trigger" || p1.Items[1].CanonicalTitle != "Super Mario World" {
		t.Fatalf("unexpected page 1: %+v", p1)
	}

	// Page 2 of snes (limit=2, offset=2): Zelda, has_more=false.
	recP2 := httptest.NewRecorder()
	h.ServeHTTP(recP2, httptest.NewRequest(http.MethodGet, "/v1/games?system=snes&limit=2&offset=2", nil))
	var p2 struct {
		Items   []storage.Game `json:"items"`
		HasMore bool           `json:"has_more"`
	}
	_ = json.Unmarshal(recP2.Body.Bytes(), &p2)
	if len(p2.Items) != 1 || p2.HasMore || p2.Items[0].CanonicalTitle != "Zelda: A Link to the Past" {
		t.Fatalf("unexpected page 2: %+v", p2)
	}

	// 3. Verify EXPLAIN QUERY PLAN uses covering browse indexes (zero TEMP B-TREE sorts).
	rawDB, err := sql.Open("sqlite", cfg.Storage.DBPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	defer rawDB.Close()
	for _, tc := range []struct {
		query     string
		wantIndex string
	}{
		{
			query:     "EXPLAIN QUERY PLAN SELECT id FROM games ORDER BY canonical_title COLLATE NOCASE ASC, id ASC LIMIT 25 OFFSET 0",
			wantIndex: "idx_games_title_nocase",
		},
		{
			query:     "EXPLAIN QUERY PLAN SELECT id FROM games WHERE system_slug = 'snes' ORDER BY canonical_title COLLATE NOCASE ASC, id ASC LIMIT 25 OFFSET 0",
			wantIndex: "idx_games_system_title_nocase",
		},
	} {
		rows, err := rawDB.Query(tc.query)
		if err != nil {
			t.Fatalf("explain failed: %v", err)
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

	// 4. Verify /v1/stats exposes version.
	recStats := httptest.NewRecorder()
	h.ServeHTTP(recStats, httptest.NewRequest(http.MethodGet, "/v1/stats", nil))
	if !strings.Contains(recStats.Body.String(), `"version":"0.2.0-test"`) {
		t.Fatalf("/v1/stats missing version: %s", recStats.Body.String())
	}

	// 5. Verify CORS preflight includes DELETE.
	corsReq := httptest.NewRequest(http.MethodOptions, "/v1/admin/prewarm", nil)
	corsReq.Header.Set("Origin", "https://retroshelf.local")
	recCORS := httptest.NewRecorder()
	h.ServeHTTP(recCORS, corsReq)
	if !strings.Contains(recCORS.Header().Get("Access-Control-Allow-Methods"), "DELETE") {
		t.Fatalf("CORS Allow-Methods = %q, want DELETE included", recCORS.Header().Get("Access-Control-Allow-Methods"))
	}

	// 6. Verify cached SVG media blob serves nosniff, restrictive CSP, and Content-Disposition: attachment.
	svgData := `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`
	if _, err := cas.CommitMediaFromReader(rootCtx, strings.NewReader(svgData), "image/svg+xml", 10<<20, "image", storage.MetaCommitInfo{
		CacheKey:  "svg-test-key",
		GameID:    &chronoID,
		Provider:  "steamgriddb",
		Endpoint:  "logos",
		MediaType: "wheel",
		Region:    "us",
	}); err != nil {
		t.Fatalf("CommitMediaFromReader svg: %v", err)
	}
	recSVG := httptest.NewRecorder()
	h.ServeHTTP(recSVG, httptest.NewRequest(http.MethodGet, "/v1/games/"+strconv.FormatInt(chronoID, 10)+"/media/wheel?region=us&fetch=false", nil))
	if recSVG.Code != http.StatusOK {
		t.Fatalf("GET svg media status = %d, want 200", recSVG.Code)
	}
	if recSVG.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("SVG missing nosniff")
	}
	if !strings.Contains(recSVG.Header().Get("Content-Security-Policy"), "script-src 'none'") {
		t.Fatalf("SVG CSP = %q, want script-src 'none'", recSVG.Header().Get("Content-Security-Policy"))
	}
	if recSVG.Header().Get("Content-Disposition") != "attachment" {
		t.Fatalf("SVG Content-Disposition = %q, want attachment", recSVG.Header().Get("Content-Disposition"))
	}

	// 7. Verify release_type & hide_unofficial filtering + precedence + 400 validation on /v1/games and /v1/games/search.
	if _, err := store.UpsertGame(rootCtx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Zelda Parallel Worlds",
		ReleaseType:    storage.ReleaseTypeROMHack,
		Source:         "launchbox",
	}); err != nil {
		t.Fatalf("seed hack: %v", err)
	}
	recHide := httptest.NewRecorder()
	h.ServeHTTP(recHide, httptest.NewRequest(http.MethodGet, "/v1/games?system=snes&hide_unofficial=true", nil))
	if recHide.Code != http.StatusOK || strings.Contains(recHide.Body.String(), "Zelda Parallel Worlds") {
		t.Fatalf("hide_unofficial=true leaked hack or failed: code=%d body=%s", recHide.Code, recHide.Body.String())
	}
	// Explicit release_type takes precedence over hide_unofficial=true and normalizes "ROM Hack".
	recRT := httptest.NewRecorder()
	h.ServeHTTP(recRT, httptest.NewRequest(http.MethodGet, "/v1/games/search?q=Zelda&hide_unofficial=true&release_type=ROM%20Hack", nil))
	if recRT.Code != http.StatusOK || !strings.Contains(recRT.Body.String(), "Zelda Parallel Worlds") {
		t.Fatalf("explicit release_type failed precedence/normalization: code=%d body=%s", recRT.Code, recRT.Body.String())
	}
	recBadRT := httptest.NewRecorder()
	h.ServeHTTP(recBadRT, httptest.NewRequest(http.MethodGet, "/v1/games?release_type=bogus", nil))
	if recBadRT.Code != http.StatusBadRequest || !strings.Contains(recBadRT.Body.String(), "invalid_release_type") {
		t.Fatalf("invalid release_type status=%d body=%s, want 400 invalid_release_type", recBadRT.Code, recBadRT.Body.String())
	}

	// 8. Verify server.ui_enabled=false returns 404 on / and /assets/app.js.
	cfgNoUI := *cfg
	cfgNoUI.Server.UIEnabled = false
	srvNoUI := api.NewServer(&cfgNoUI, store, cas, flusher, systems, ssSvc, quota, logger)
	for _, p := range []string{"/", "/assets/app.js"} {
		rec := httptest.NewRecorder()
		srvNoUI.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("ui_enabled=false GET %s status = %d, want 404", p, rec.Code)
		}
	}
}
