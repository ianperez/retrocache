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
	ssClient := screenscraper.NewClient(cfg, upstream.NewHTTPClient(upstream.TransportOptions{AllowLoopback: true}), quota, logger)
	ssSvc := screenscraper.NewService(cfg, store, cas, flusher, systems, ssClient, sched, quota, logger)
	agg := provider.NewAggregator(cfg, store, cas, flusher, systems, ssSvc, nil, nil, nil, logger)
	defer func() {
		cancelRoot()
		sched.Wait()
		_ = store.Close()
	}()

	srv := api.NewServer(cfg, store, cas, flusher, systems, ssSvc, agg, quota, logger)
	srv.SetVersion("0.2.0-test")
	h := srv.Handler()

	// 1. Empty catalog returns "items": [] (not null), and empty /v1/stats maps serialize as {} (not null).
	recEmpty := httptest.NewRecorder()
	h.ServeHTTP(recEmpty, httptest.NewRequest(http.MethodGet, "/v1/games", nil))
	if recEmpty.Code != http.StatusOK {
		t.Fatalf("GET /v1/games empty status = %d, want 200", recEmpty.Code)
	}
	if strings.Contains(recEmpty.Body.String(), `"items":null`) {
		t.Fatalf("expected empty array, got: %s", recEmpty.Body.String())
	}
	recEmptyStats := httptest.NewRecorder()
	h.ServeHTTP(recEmptyStats, httptest.NewRequest(http.MethodGet, "/v1/stats", nil))
	if recEmptyStats.Code != http.StatusOK {
		t.Fatalf("GET /v1/stats empty status = %d, want 200", recEmptyStats.Code)
	}
	for _, must := range []string{`"games_by_source":{}`, `"rom_hashes_by_source":{}`, `"media_assets_by_source":{}`} {
		if !strings.Contains(recEmptyStats.Body.String(), must) {
			t.Fatalf("empty /v1/stats missing %s: %s", must, recEmptyStats.Body.String())
		}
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
			query:     "EXPLAIN QUERY PLAN SELECT id FROM games ORDER BY sort_title COLLATE NOCASE ASC, id ASC LIMIT 25 OFFSET 0",
			wantIndex: "idx_games_sort_title",
		},
		{
			query:     "EXPLAIN QUERY PLAN SELECT id FROM games WHERE system_slug = 'snes' ORDER BY sort_title COLLATE NOCASE ASC, id ASC LIMIT 25 OFFSET 0",
			wantIndex: "idx_games_system_sort_title",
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
	srvNoUI := api.NewServer(&cfgNoUI, store, cas, flusher, systems, ssSvc, agg, quota, logger)
	for _, p := range []string{"/", "/assets/app.js"} {
		rec := httptest.NewRecorder()
		srvNoUI.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("ui_enabled=false GET %s status = %d, want 404", p, rec.Code)
		}
	}
}

func TestStatsPerSourceBreakdownsAndIndexes(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "retrocache.db")
	cfg.Storage.MediaDir = filepath.Join(tmp, "media")

	ctx := context.Background()
	store, err := storage.Open(ctx, cfg.Storage.DBPath, systems)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer store.Close()

	cas, err := storage.NewMediaCAS(store, cfg.Storage.MediaDir, logger)
	if err != nil {
		t.Fatalf("NewMediaCAS: %v", err)
	}

	// Seed mixed-case "LaunchBox" + lowercase "launchbox" + "libretro" games and multi-source hashes.
	g1, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World",
		Source:         "launchbox",
		RomHashes: []storage.RomHash{
			{CRC32: "11111111", Source: "libretro"},
			{CRC32: "22222222", Source: "esde"},
		},
	})
	if err != nil {
		t.Fatalf("UpsertGame g1: %v", err)
	}
	if _, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Chrono Trigger",
		Source:         "LaunchBox", // mixed case must accumulate under "launchbox"
	}); err != nil {
		t.Fatalf("UpsertGame g2: %v", err)
	}
	if _, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "nes",
		CanonicalTitle: "Unmerged DAT Title (Japan)",
		Source:         "libretro",
		RomHashes:      []storage.RomHash{{CRC32: "33333333", Source: "Libretro"}},
	}); err != nil {
		t.Fatalf("UpsertGame g3: %v", err)
	}

	// Valid media asset (status 200, non-null blob) -> counted under "esde".
	if _, err := cas.CommitMediaFromReader(ctx, strings.NewReader("fake-png-bytes"), "image/png", 1<<20, "image", storage.MetaCommitInfo{
		CacheKey:  "esde-cover-1",
		GameID:    &g1,
		Provider:  "esde",
		Endpoint:  "esde_import",
		MediaType: "box-2D",
	}); err != nil {
		t.Fatalf("CommitMediaFromReader: %v", err)
	}
	// Negative 404 media asset (blob_sha256 IS NULL) -> MUST be excluded from media_assets_by_source.
	if err := cas.PutNegativeMediaAsset(ctx, storage.MediaAsset{
		CacheKey:  "ss-miss-1",
		GameID:    &g1,
		Provider:  "screenscraper",
		Endpoint:  "mediaJeu",
		MediaType: "video",
	}); err != nil {
		t.Fatalf("PutNegativeMediaAsset: %v", err)
	}

	st, err := store.GetStorageStats(ctx)
	if err != nil {
		t.Fatalf("GetStorageStats: %v", err)
	}
	if st.GamesCount != 3 || st.GamesBySource["launchbox"] != 2 || st.GamesBySource["libretro"] != 1 {
		t.Fatalf("unexpected GamesBySource: total=%d map=%+v", st.GamesCount, st.GamesBySource)
	}
	if st.RomHashesCount != 3 || st.RomHashesBySource["libretro"] != 2 || st.RomHashesBySource["esde"] != 1 {
		t.Fatalf("unexpected RomHashesBySource: total=%d map=%+v", st.RomHashesCount, st.RomHashesBySource)
	}
	if st.MediaAssetsBySource["esde"] != 1 || st.MediaAssetsBySource["screenscraper"] != 0 {
		t.Fatalf("unexpected MediaAssetsBySource (negative 404 should be excluded): %+v", st.MediaAssetsBySource)
	}

	// Verify EXPLAIN QUERY PLAN uses all three 007_source_stats_indexes without TEMP B-TREE.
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
			query:     "EXPLAIN QUERY PLAN SELECT source_priority, COUNT(1) FROM games GROUP BY source_priority",
			wantIndex: "idx_games_source_priority",
		},
		{
			query:     "EXPLAIN QUERY PLAN SELECT source, COUNT(1) FROM rom_hashes GROUP BY source",
			wantIndex: "idx_rom_hashes_source",
		},
		{
			query:     "EXPLAIN QUERY PLAN SELECT provider, COUNT(1) FROM media_assets WHERE status_code = 200 AND blob_sha256 IS NOT NULL GROUP BY provider",
			wantIndex: "idx_media_assets_provider_valid",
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
}

func TestCatalogTotalDeepOffsetAndLetterJump(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "retrocache.db")
	cfg.Storage.MediaDir = filepath.Join(tmp, "media")
	cfg.Server.UIEnabled = false

	ctx, cancelRoot := context.WithCancel(context.Background())
	store, err := storage.Open(ctx, cfg.Storage.DBPath, systems)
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
	quota := upstream.NewQuotaGuard(ctx, "screenscraper", store, 2, 20, nil, logger)
	sched := upstream.NewScheduler(ctx, 2, 600, quota, logger)
	ssClient := screenscraper.NewClient(cfg, upstream.NewHTTPClient(upstream.TransportOptions{AllowLoopback: true}), quota, logger)
	ssSvc := screenscraper.NewService(cfg, store, cas, flusher, systems, ssClient, sched, quota, logger)
	agg := provider.NewAggregator(cfg, store, cas, flusher, systems, ssSvc, nil, nil, nil, logger)
	defer func() {
		cancelRoot()
		sched.Wait()
		_ = store.Close()
	}()
	srv := api.NewServer(cfg, store, cas, flusher, systems, ssSvc, agg, quota, logger)
	h := srv.Handler()

	// 1. Empty DB must serialize "total":0 explicitly (never omitted) on browse and punctuation-only search.
	for _, p := range []string{"/v1/games", "/v1/games/search?q=!!!"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", p, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"total":0`) {
			t.Fatalf("GET %s missing explicit \"total\":0 in body: %s", p, rec.Body.String())
		}
	}

	// 2. Seed diverse games across systems, release types, digits/symbols, leading "The ", A-Z, and non-ASCII post-Z.
	seed := []storage.UpsertGameInput{
		{SystemSlug: "nes", CanonicalTitle: "1942", ReleaseType: "official", Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "[BIOS] Satellaview", ReleaseType: "bios", Source: "libretro"},
		{SystemSlug: "snes", CanonicalTitle: "The $1,000,000 Pyramid", ReleaseType: "official", Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "Axelay", ReleaseType: "official", Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "Bomberman", ReleaseType: "official", Source: "launchbox"},
		{SystemSlug: "nes", CanonicalTitle: "Castlevania", ReleaseType: "official", Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "Donkey Kong Country", ReleaseType: "official", Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "The Legend of Zelda: A Link to the Past", ReleaseType: "official", Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "Mario Kaizo (Hack)", ReleaseType: "rom_hack", Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "Super Mario World", ReleaseType: "official", Source: "launchbox"},
		{SystemSlug: "nes", CanonicalTitle: "Zelda II", ReleaseType: "official", Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "Zelda Parallel Worlds", ReleaseType: "rom_hack", Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "ドラゴンクエスト", ReleaseType: "official", Source: "launchbox"},
	}
	for _, in := range seed {
		if _, err := store.UpsertGame(ctx, in); err != nil {
			t.Fatalf("UpsertGame %q: %v", in.CanonicalTitle, err)
		}
	}

	// Verify ComputeSortTitle edge cases directly.
	for _, tc := range []struct {
		in, want string
	}{
		{"The Legend of Zelda", "Legend of Zelda"},
		{"the  witcher", "witcher"},
		{"The $1,000,000 Pyramid", "$1,000,000 Pyramid"},
		{"The", "The"},
		{"The   ", "The   "},
		{"A Boy and His Blob", "A Boy and His Blob"},
	} {
		if got := storage.ComputeSortTitle(tc.in); got != tc.want {
			t.Fatalf("ComputeSortTitle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	type pageResp struct {
		Items   []storage.Game `json:"items"`
		Limit   int            `json:"limit"`
		Offset  int            `json:"offset"`
		Total   int64          `json:"total"`
		HasMore bool           `json:"has_more"`
	}
	getPage := func(path string) pageResp {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body.String())
		}
		var out pageResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return out
	}

	// 3. Verify total accuracy across filters, limit=200 support, & release_type precedence over hide_unofficial.
	all := getPage("/v1/games?limit=200")
	if all.Total != 13 || len(all.Items) != 13 || all.Limit != 200 || all.HasMore {
		t.Fatalf("unfiltered browse: total=%d len=%d limit=%d hasMore=%v", all.Total, len(all.Items), all.Limit, all.HasMore)
	}
	offOnly := getPage("/v1/games?hide_unofficial=true&limit=50")
	if offOnly.Total != 10 || len(offOnly.Items) != 10 || offOnly.HasMore {
		t.Fatalf("hide_unofficial browse: total=%d len=%d hasMore=%v", offOnly.Total, len(offOnly.Items), offOnly.HasMore)
	}
	snesOff := getPage("/v1/games?system=snes&hide_unofficial=true&limit=50")
	if snesOff.Total != 7 || len(snesOff.Items) != 7 {
		t.Fatalf("snes+hide_unofficial: total=%d len=%d", snesOff.Total, len(snesOff.Items))
	}
	// Explicit release_type takes precedence over hide_unofficial=true (including display alias "ROM Hack").
	hacks := getPage("/v1/games?release_type=ROM+Hack&hide_unofficial=true&limit=50")
	if hacks.Total != 2 || len(hacks.Items) != 2 {
		t.Fatalf("release_type=ROM Hack precedence: total=%d len=%d", hacks.Total, len(hacks.Items))
	}
	// Filtered FTS5 search total.
	marioAll := getPage("/v1/games/search?q=mario&limit=1")
	if marioAll.Total != 2 || len(marioAll.Items) != 1 || !marioAll.HasMore {
		t.Fatalf("search mario: total=%d len=%d hasMore=%v", marioAll.Total, len(marioAll.Items), marioAll.HasMore)
	}
	marioOff := getPage("/v1/games/search?q=mario&hide_unofficial=true&limit=10")
	if marioOff.Total != 1 || len(marioOff.Items) != 1 || marioOff.HasMore {
		t.Fatalf("search mario hide_unofficial: total=%d len=%d hasMore=%v", marioOff.Total, len(marioOff.Items), marioOff.HasMore)
	}

	// 4. Out-of-range offset returns empty items, has_more=false, exact total.
	pastEnd := getPage("/v1/games?hide_unofficial=true&limit=5&offset=100")
	if pastEnd.Total != 10 || len(pastEnd.Items) != 0 || pastEnd.HasMore {
		t.Fatalf("offset >= total: total=%d len=%d hasMore=%v", pastEnd.Total, len(pastEnd.Items), pastEnd.HasMore)
	}

	// 5. Reverse-scan deep-offset parity (offset > total/2) must match exact ASC order of full list.
	for _, off := range []int{6, 7, 8, 9} {
		page := getPage("/v1/games?hide_unofficial=true&limit=2&offset=" + strconv.Itoa(off))
		wantEnd := min(off+2, len(offOnly.Items))
		wantSlice := offOnly.Items[off:wantEnd]
		if page.Total != 10 || len(page.Items) != len(wantSlice) || page.HasMore != (wantEnd < len(offOnly.Items)) {
			t.Fatalf("deep offset=%d mismatch: got len=%d total=%d hasMore=%v", off, len(page.Items), page.Total, page.HasMore)
		}
		for i := range wantSlice {
			if page.Items[i].ID != wantSlice[i].ID {
				t.Fatalf("deep offset=%d item[%d]: got %q (id=%d), want %q (id=%d)",
					off, i, page.Items[i].CanonicalTitle, page.Items[i].ID, wantSlice[i].CanonicalTitle, wantSlice[i].ID)
			}
		}
	}

	// 6. GET /v1/games/jump validation & exact sort_title offsets (ignoring leading "The ").
	type jumpResp struct {
		Letter string `json:"letter"`
		Offset int64  `json:"offset"`
		Total  int64  `json:"total"`
	}
	getJump := func(path string) jumpResp {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body.String())
		}
		var out jumpResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return out
	}

	// Official sort_title order:
	// [0] The $1,000,000 Pyramid ("$1,000,000 Pyramid"), [1] 1942, [2] Axelay, [3] Bomberman,
	// [4] Castlevania, [5] Donkey Kong Country, [6] The Legend of Zelda: A Link to the Past ("Legend of Zelda..."),
	// [7] Super Mario World, [8] Zelda II, [9] ドラゴンクエスト
	jHash := getJump("/v1/games/jump?letter=%23&hide_unofficial=true")
	if jHash.Letter != "#" || jHash.Offset != 0 || jHash.Total != 10 {
		t.Fatalf("jump %%23: %+v", jHash)
	}
	if offOnly.Items[0].CanonicalTitle != "The $1,000,000 Pyramid" {
		t.Fatalf("expected leading-The symbol title at offset 0, got %q", offOnly.Items[0].CanonicalTitle)
	}
	jB := getJump("/v1/games/jump?letter=b&hide_unofficial=true")
	if jB.Letter != "B" || jB.Offset != 3 || jB.Total != 10 {
		t.Fatalf("jump b (want Bomberman at offset 3, right after Axelay): %+v", jB)
	}
	if offOnly.Items[jB.Offset].CanonicalTitle != "Bomberman" || offOnly.Items[jB.Offset-1].CanonicalTitle != "Axelay" {
		t.Fatalf("unexpected neighbors around B jump: prev=%q cur=%q",
			offOnly.Items[jB.Offset-1].CanonicalTitle, offOnly.Items[jB.Offset].CanonicalTitle)
	}
	// Leading "The " must sort under 'L' ("The Legend of Zelda: A Link to the Past") and NOT under 'T'.
	jL := getJump("/v1/games/jump?letter=L&hide_unofficial=true")
	if jL.Offset != 6 || offOnly.Items[jL.Offset].CanonicalTitle != "The Legend of Zelda: A Link to the Past" {
		t.Fatalf("jump L expected The Legend of Zelda at offset 6, got %+v (%q)", jL, offOnly.Items[jL.Offset].CanonicalTitle)
	}
	// System + letter past last ASCII letter in NES ([0] 1942, [1] Castlevania, [2] Zelda II).
	jNesZ := getJump("/v1/games/jump?letter=Z&system=nes&hide_unofficial=true")
	if jNesZ.Offset != 2 || jNesZ.Total != 3 {
		t.Fatalf("jump nes Z: %+v", jNesZ)
	}
	// release_type=bios -> 'A' is offset 1 == total.
	jBiosA := getJump("/v1/games/jump?letter=A&release_type=bios")
	if jBiosA.Offset != 1 || jBiosA.Total != 1 {
		t.Fatalf("jump bios A (past last title): %+v", jBiosA)
	}

	// Invalid letter values (missing, multi-char, digit, Unicode long-s U+017F %C5%BF) -> 400 invalid_letter.
	for _, bad := range []string{
		"/v1/games/jump",
		"/v1/games/jump?letter=AB",
		"/v1/games/jump?letter=1",
		"/v1/games/jump?letter=%C5%BF",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, bad, nil))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_letter") {
			t.Fatalf("GET %s = %d (%s), want 400 invalid_letter", bad, rec.Code, rec.Body.String())
		}
	}

	// 7. Per-row EXPLAIN QUERY PLAN check: every games access uses USING COVERING INDEX, zero bare SCAN games or TEMP B-TREE.
	rawDB, err := sql.Open("sqlite", cfg.Storage.DBPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	defer rawDB.Close()

	for _, q := range []string{
		`EXPLAIN QUERY PLAN SELECT (SELECT COUNT(1) FROM games) - (SELECT COUNT(1) FROM games WHERE release_type IN ('rom_hack','homebrew','unlicensed','prototype','demo','bios'))`,
		`EXPLAIN QUERY PLAN SELECT (SELECT COUNT(1) FROM games WHERE sort_title COLLATE NOCASE < 'M') - (SELECT COUNT(1) FROM games WHERE release_type IN ('rom_hack','homebrew','unlicensed','prototype','demo','bios') AND sort_title COLLATE NOCASE < 'M')`,
	} {
		rows, err := rawDB.Query(q)
		if err != nil {
			t.Fatalf("explain %q: %v", q, err)
		}
		var lines []string
		coveringCount := 0
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err == nil {
				lines = append(lines, detail)
				if strings.Contains(detail, "TEMP B-TREE") {
					t.Fatalf("unexpected TEMP B-TREE in %q:\n%s", q, detail)
				}
				if strings.Contains(detail, "games") {
					if !strings.Contains(detail, "USING COVERING INDEX") {
						t.Fatalf("non-covering table scan in %q:\n%s", q, detail)
					}
					coveringCount++
				}
			}
		}
		_ = rows.Close()
		if coveringCount < 2 {
			t.Fatalf("expected >=2 covering index accesses for %q, got %d:\n%s", q, coveringCount, strings.Join(lines, "\n"))
		}
	}
}

func TestPhase1ESDELookupMatchHeadersIncludeMediaAndSeedConflict(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "retrocache.db")
	cfg.Storage.MediaDir = filepath.Join(tmp, "media")
	cfg.Server.UIEnabled = false

	// 1. Seed a conflicting auto-provisioned "ss-107" row (screenscraper_id=107) and verify
	// reopening the DB resolves the UNIQUE conflict cleanly when seeding "satellaview" (id=107).
	ctx, cancelRoot := context.WithCancel(context.Background())
	store1, err := storage.Open(ctx, cfg.Storage.DBPath, systems)
	if err != nil {
		cancelRoot()
		t.Fatalf("storage.Open initial: %v", err)
	}
	if _, err := store1.WriteDB().ExecContext(ctx, `UPDATE systems SET screenscraper_id = NULL WHERE slug = 'satellaview'`); err != nil {
		t.Fatalf("clear satellaview ss id: %v", err)
	}
	if _, err := store1.WriteDB().ExecContext(ctx, `INSERT INTO systems (slug, display_name, screenscraper_id) VALUES ('ss-107', 'ss-107', 107)`); err != nil {
		t.Fatalf("insert conflicting ss-107: %v", err)
	}
	_ = store1.Close()

	store, err := storage.Open(ctx, cfg.Storage.DBPath, systems)
	if err != nil {
		cancelRoot()
		t.Fatalf("storage.Open with conflicting ss-107: %v", err)
	}
	cas, err := storage.NewMediaCAS(store, cfg.Storage.MediaDir, logger)
	if err != nil {
		_ = store.Close()
		cancelRoot()
		t.Fatalf("NewMediaCAS: %v", err)
	}
	flusher := storage.NewHitFlusher(store, logger)
	quota := upstream.NewQuotaGuard(ctx, "screenscraper", store, 2, 20, nil, logger)
	quota.UpdateFromUserInfo(ctx, 12, 20000, 2, "1")
	sched := upstream.NewScheduler(ctx, 2, 600, quota, logger)
	ssClient := screenscraper.NewClient(cfg, upstream.NewHTTPClient(upstream.TransportOptions{AllowLoopback: true}), quota, logger)
	ssSvc := screenscraper.NewService(cfg, store, cas, flusher, systems, ssClient, sched, quota, logger)
	agg := provider.NewAggregator(cfg, store, cas, flusher, systems, ssSvc, nil, nil, nil, logger)
	defer func() {
		cancelRoot()
		sched.Wait()
		_ = store.Close()
	}()
	srv := api.NewServer(cfg, store, cas, flusher, systems, ssSvc, agg, quota, logger)
	h := srv.Handler()

	// Verify satellaview reclaimed screenscraper_id=107 cleanly.
	var satSSID sql.NullInt64
	if err := store.ReadDB().QueryRowContext(ctx, `SELECT screenscraper_id FROM systems WHERE slug = 'satellaview'`).Scan(&satSSID); err != nil || !satSSID.Valid || satSSID.Int64 != 107 {
		t.Fatalf("satellaview screenscraper_id = %+v (err=%v), want 107", satSSID, err)
	}

	// 2. Seed two SNES games: one with cached cover + negative 404 video, one with zero media.
	g1, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Metroid",
		ReleaseType:    "official",
		Source:         "launchbox",
		RomHashes: []storage.RomHash{
			{CRC32: "D63ED5F8", MD5: "21f3e98df4780ee1c667b84e57d88675", RomFilename: "Super Metroid (Japan, USA).sfc", Source: "libretro"},
		},
	})
	if err != nil {
		t.Fatalf("UpsertGame g1: %v", err)
	}
	g2, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Metroid: Redesign",
		ReleaseType:    "rom_hack",
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatalf("UpsertGame g2: %v", err)
	}
	if _, err := cas.CommitMediaFromReader(ctx, strings.NewReader("fake-png-cover"), "image/png", 1<<20, "image", storage.MetaCommitInfo{
		CacheKey:  "p1-sm-cover",
		GameID:    &g1,
		Provider:  "esde",
		Endpoint:  "esde_import",
		MediaType: "box-2D",
		Region:    "us",
	}); err != nil {
		t.Fatalf("CommitMediaFromReader: %v", err)
	}
	if err := cas.PutNegativeMediaAsset(ctx, storage.MediaAsset{
		CacheKey:  "p1-sm-vid-404",
		GameID:    &g1,
		Provider:  "screenscraper",
		Endpoint:  "mediaJeu",
		MediaType: "video",
	}); err != nil {
		t.Fatalf("PutNegativeMediaAsset: %v", err)
	}

	// 3. Test ListGameMediaBatch directly (empty slice, deduplication, negative 404 exclusion).
	emptyBatch, err := cas.ListGameMediaBatch(ctx, nil)
	if err != nil || len(emptyBatch) != 0 {
		t.Fatalf("ListGameMediaBatch(nil) = %v, %v", emptyBatch, err)
	}
	batch, err := cas.ListGameMediaBatch(ctx, []int64{g1, g2, g1})
	if err != nil {
		t.Fatalf("ListGameMediaBatch: %v", err)
	}
	if len(batch[g1]) != 1 || batch[g1][0].MediaType != "box-2D" || len(batch[g2]) != 0 {
		t.Fatalf("unexpected ListGameMediaBatch result: %+v", batch)
	}

	// 4. Test X-RetroCache-Match, X-RetroCache-Quota-*, and cross-endpoint ETag parity on /v1/games/lookup.
	recMD5 := httptest.NewRecorder()
	h.ServeHTTP(recMD5, httptest.NewRequest(http.MethodGet, "/v1/games/lookup?system=snes&md5=21f3e98df4780ee1c667b84e57d88675", nil))
	if recMD5.Code != http.StatusOK {
		t.Fatalf("lookup by md5 = %d: %s", recMD5.Code, recMD5.Body.String())
	}
	if got := recMD5.Header().Get("X-RetroCache-Match"); got != "md5" {
		t.Fatalf("X-RetroCache-Match = %q, want md5", got)
	}
	if recMD5.Header().Get("X-RetroCache-Quota-Used") != "12" || recMD5.Header().Get("X-RetroCache-Quota-Max") != "20000" {
		t.Fatalf("unexpected quota headers: used=%q max=%q", recMD5.Header().Get("X-RetroCache-Quota-Used"), recMD5.Header().Get("X-RetroCache-Quota-Max"))
	}
	etag := recMD5.Header().Get("ETag")
	reqByID := httptest.NewRequest(http.MethodGet, "/v1/games/"+strconv.FormatInt(g1, 10), nil)
	reqByID.Header.Set("If-None-Match", etag)
	recByID := httptest.NewRecorder()
	h.ServeHTTP(recByID, reqByID)
	if recByID.Code != http.StatusNotModified {
		t.Fatalf("cross-endpoint ETag mismatch: /v1/games/%d returned %d, want 304", g1, recByID.Code)
	}

	// 5. Test ?allow_filename_fallback=true when MD5 misses vs default false.
	recNoFallback := httptest.NewRecorder()
	h.ServeHTTP(recNoFallback, httptest.NewRequest(http.MethodGet, "/v1/games/lookup?system=snes&md5=00000000000000000000000000000000&filename=Super+Metroid+(Japan,+USA).sfc", nil))
	if recNoFallback.Code != http.StatusNotFound {
		t.Fatalf("lookup with mismatched md5 without allow_filename_fallback = %d, want 404", recNoFallback.Code)
	}
	recFallback := httptest.NewRecorder()
	h.ServeHTTP(recFallback, httptest.NewRequest(http.MethodGet, "/v1/games/lookup?system=snes&md5=00000000000000000000000000000000&filename=Super+Metroid+(Japan,+USA).sfc&allow_filename_fallback=true", nil))
	if recFallback.Code != http.StatusOK || recFallback.Header().Get("X-RetroCache-Match") != "filename" {
		t.Fatalf("lookup with allow_filename_fallback=true = %d (match=%q), want 200 filename", recFallback.Code, recFallback.Header().Get("X-RetroCache-Match"))
	}

	// 6. Test /v1/games/search?include_media=true vs false.
	recSearchPlain := httptest.NewRecorder()
	h.ServeHTTP(recSearchPlain, httptest.NewRequest(http.MethodGet, "/v1/games/search?q=Super+Metroid&system=snes", nil))
	if recSearchPlain.Code != http.StatusOK || strings.Contains(recSearchPlain.Body.String(), `"media"`) {
		t.Fatalf("search without include_media should omit media key: code=%d body=%s", recSearchPlain.Code, recSearchPlain.Body.String())
	}

	recSearchMedia := httptest.NewRecorder()
	h.ServeHTTP(recSearchMedia, httptest.NewRequest(http.MethodGet, "/v1/games/search?q=Super+Metroid&system=snes&include_media=true", nil))
	if recSearchMedia.Code != http.StatusOK {
		t.Fatalf("search with include_media=true = %d: %s", recSearchMedia.Code, recSearchMedia.Body.String())
	}
	var searchWithMedia struct {
		Items []api.GameDetailResponse `json:"items"`
		Total int64                    `json:"total"`
	}
	if err := json.Unmarshal(recSearchMedia.Body.Bytes(), &searchWithMedia); err != nil {
		t.Fatalf("decode search include_media=true: %v", err)
	}
	if searchWithMedia.Total != 2 || len(searchWithMedia.Items) != 2 {
		t.Fatalf("unexpected include_media search count: total=%d len=%d", searchWithMedia.Total, len(searchWithMedia.Items))
	}
	if len(searchWithMedia.Items[0].Media) != 1 || searchWithMedia.Items[0].Media[0].ESDEAlias != "covers" {
		t.Fatalf("expected 1 cover media on Super Metroid, got %+v", searchWithMedia.Items[0].Media)
	}
	// Second item (0 media) must still serialize "media":[] explicitly.
	if !strings.Contains(recSearchMedia.Body.String(), `"media":[]`) {
		t.Fatalf("expected explicit empty \"media\":[] for 0-media item in body: %s", recSearchMedia.Body.String())
	}

	// 7. Test X-RetroCache-Error: quota_exceeded on 503 when ScreenScraper daily quota breaker is tripped.
	cfg.ScreenScraper.DevID = "dev"
	cfg.ScreenScraper.DevPassword = "pass"
	cfg.ScreenScraper.SSID = "user"
	cfg.ScreenScraper.SSPassword = "secret"
	quota.RecordUpstreamStatus(ctx, 430)
	recQuota := httptest.NewRecorder()
	h.ServeHTTP(recQuota, httptest.NewRequest(http.MethodGet, "/v1/games/lookup?system=snes&md5=11111111111111111111111111111111&fetch=true", nil))
	if recQuota.Code != http.StatusServiceUnavailable {
		t.Fatalf("lookup with tripped quota breaker = %d, want 503: %s", recQuota.Code, recQuota.Body.String())
	}
	if got := recQuota.Header().Get("X-RetroCache-Error"); got != "quota_exceeded" {
		t.Fatalf("X-RetroCache-Error = %q, want quota_exceeded", got)
	}
	if recQuota.Header().Get("X-RetroCache-Quota-Used") != "12" || recQuota.Header().Get("X-RetroCache-Quota-Max") != "20000" {
		t.Fatalf("unexpected quota headers on 503: used=%q max=%q", recQuota.Header().Get("X-RetroCache-Quota-Used"), recQuota.Header().Get("X-RetroCache-Quota-Max"))
	}
}
