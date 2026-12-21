package prewarm

import (
	"archive/tar"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"
)

func TestLaunchBoxESRBAndESDEKidGameExclusion(t *testing.T) {
	ctx := context.Background()
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	tmp := t.TempDir()
	store, err := storage.Open(ctx, filepath.Join(tmp, "retrocache.db"), systems)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer store.Close()

	// 1. LaunchBox XML with ESRB values (including Not Rated).
	lbXML := `<?xml version="1.0" standalone="yes"?>
<LaunchBox>
  <Game>
    <Name>Super Metroid</Name>
    <DatabaseID>101</DatabaseID>
    <Platform>Super Nintendo Entertainment System</Platform>
    <ReleaseType>Released</ReleaseType>
    <ESRB>E - Everyone</ESRB>
  </Game>
  <Game>
    <Name>Chrono Trigger</Name>
    <DatabaseID>102</DatabaseID>
    <Platform>Super Nintendo Entertainment System</Platform>
    <ReleaseType>Released</ReleaseType>
    <ESRB>E10+ - Everyone 10+</ESRB>
  </Game>
  <Game>
    <Name>Unrated Gem</Name>
    <DatabaseID>103</DatabaseID>
    <Platform>Super Nintendo Entertainment System</Platform>
    <ReleaseType>Released</ReleaseType>
    <ESRB>Not Rated</ESRB>
  </Game>
</LaunchBox>`
	lbPath := filepath.Join(tmp, "Metadata.xml")
	if err := os.WriteFile(lbPath, []byte(lbXML), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := ImportLaunchBox(ctx, store, systems, LaunchBoxOptions{FilePath: lbPath}, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("ImportLaunchBox: %v", err)
	}

	assertRatings := func(title string, want []string) {
		t.Helper()
		games, _, err := store.SearchGames(ctx, title, "snes", 10, 0)
		if err != nil || len(games) == 0 {
			t.Fatalf("SearchGames(%q) failed: games=%d err=%v", title, len(games), err)
		}
		if !slices.Equal(games[0].AgeRatings, want) {
			t.Fatalf("%q age_ratings = %v, want %v", title, games[0].AgeRatings, want)
		}
	}
	assertRatings("Super Metroid", []string{"ESRB:E"})
	assertRatings("Chrono Trigger", []string{"ESRB:E10+"})
	assertRatings("Unrated Gem", []string{})

	// 2. ES-DE gamelist with <kidgame>true</kidgame> MUST NOT populate age_ratings even with ImportMetadata=true.
	esdeDir := filepath.Join(tmp, "esde")
	if err := os.MkdirAll(filepath.Join(esdeDir, "gamelists", "snes"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	gamelist := `<?xml version="1.0"?>
<gameList>
  <game>
    <path>./Kid Game Test.sfc</path>
    <name>Kid Game Test</name>
    <desc>A game tagged kidgame in ES-DE.</desc>
    <kidgame>true</kidgame>
  </game>
</gameList>`
	if err := os.WriteFile(filepath.Join(esdeDir, "gamelists", "snes", "gamelist.xml"), []byte(gamelist), 0o644); err != nil {
		t.Fatalf("WriteFile gamelist: %v", err)
	}
	cfg := config.Default()
	if _, err := ImportESDE(ctx, cfg, store, nil, systems, ESDEOptions{
		ESDEDir:        esdeDir,
		SystemSlug:     "snes",
		ImportMedia:    false,
		ImportMetadata: true,
	}, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("ImportESDE: %v", err)
	}
	assertRatings("Kid Game Test", []string{})
}

func TestSnapshotExportScrubsRestrictedAgeRatingsAndPre009Import(t *testing.T) {
	ctx := context.Background()
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	tmp := t.TempDir()
	srcStore, err := storage.Open(ctx, filepath.Join(tmp, "src.db"), systems)
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer srcStore.Close()

	// Open-source LaunchBox game with ESRB:E
	lbID := int64(500)
	if _, err := srcStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Solaris Open Alpha",
		AgeRatings:     []string{"ESRB:E"},
		LaunchBoxID:    &lbID,
		Source:         "launchbox",
	}); err != nil {
		t.Fatalf("UpsertGame launchbox: %v", err)
	}

	// Merged game whose age_ratings came from restricted ScreenScraper
	lbID2 := int64(501)
	if _, err := srcStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Nebula Restricted Beta",
		Description:    "Community synopsis from LaunchBox",
		LaunchBoxID:    &lbID2,
		Source:         "launchbox",
	}); err != nil {
		t.Fatalf("UpsertGame merged open: %v", err)
	}
	ssID := int64(9999)
	if _, err := srcStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:      "snes",
		CanonicalTitle:  "Nebula Restricted Beta",
		AgeRatings:      []string{"ESRB:M", "PEGI:18"},
		ScreenScraperID: &ssID,
		Source:          "screenscraper",
	}); err != nil {
		t.Fatalf("UpsertGame merged screenscraper: %v", err)
	}

	// Export WITHOUT restricted providers -> LaunchBox ESRB:E survives, ScreenScraper age_ratings scrubbed to [].
	snapPath := filepath.Join(tmp, "open.tar.zst")
	manifest, err := ExportSnapshot(ctx, srcStore, nil, nil, SnapshotExportOptions{
		OutputPath:        snapPath,
		MetadataOnly:      true,
		IncludeRestricted: false,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	if !manifest.Redistributable {
		t.Fatalf("expected redistributable snapshot, got restricted=%v", manifest.ContainsRestrictedProviders)
	}

	dstStore, err := storage.Open(ctx, filepath.Join(tmp, "dst.db"), systems)
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	defer dstStore.Close()
	if _, err := ImportSnapshot(ctx, dstStore, nil, SnapshotImportOptions{InputPath: snapPath}, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("ImportSnapshot: %v", err)
	}

	openGames, _, _ := dstStore.SearchGames(ctx, "Solaris Open Alpha", "snes", 5, 0)
	if len(openGames) != 1 || !slices.Equal(openGames[0].AgeRatings, []string{"ESRB:E"}) {
		t.Fatalf("expected LaunchBox age_ratings preserved, got %+v", openGames)
	}
	mergedGames, _, _ := dstStore.SearchGames(ctx, "Nebula Restricted Beta", "snes", 5, 0)
	if len(mergedGames) != 1 || len(mergedGames[0].AgeRatings) != 0 {
		t.Fatalf("expected restricted ScreenScraper age_ratings scrubbed to [], got %+v", mergedGames)
	}
	if _, has := mergedGames[0].FieldSources["age_ratings"]; has {
		t.Fatalf("expected restricted field_sources[age_ratings] removed, got %+v", mergedGames[0].FieldSources)
	}

	// Verify pre-009 snapshot DB (lacking age_ratings_json column) imports cleanly.
	pre009Snap := buildPre009SnapshotArchive(t, tmp)
	pre009Dst, err := storage.Open(ctx, filepath.Join(tmp, "pre009-dst.db"), systems)
	if err != nil {
		t.Fatalf("Open pre009-dst: %v", err)
	}
	defer pre009Dst.Close()
	res, err := ImportSnapshot(ctx, pre009Dst, nil, SnapshotImportOptions{InputPath: pre009Snap}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("ImportSnapshot pre-009: %v", err)
	}
	if res.GamesCreated != 1 {
		t.Fatalf("expected 1 game created from pre-009 snapshot, got %d", res.GamesCreated)
	}
	legacyGames, _, _ := pre009Dst.SearchGames(ctx, "Legacy Pre009 Game", "snes", 5, 0)
	if len(legacyGames) != 1 || len(legacyGames[0].AgeRatings) != 0 {
		t.Fatalf("expected pre-009 game with empty age_ratings, got %+v", legacyGames)
	}
}

func buildPre009SnapshotArchive(t *testing.T, dir string) string {
	t.Helper()
	dbPath := filepath.Join(dir, "pre009.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open pre009: %v", err)
	}
	_, err = db.Exec(`
		CREATE TABLE games (
			id INTEGER PRIMARY KEY,
			system_slug TEXT NOT NULL,
			canonical_title TEXT NOT NULL,
			alt_titles_json TEXT NOT NULL DEFAULT '[]',
			description TEXT NOT NULL DEFAULT '',
			release_date TEXT,
			developer TEXT,
			publisher TEXT,
			genres_json TEXT NOT NULL DEFAULT '[]',
			players TEXT,
			rating REAL,
			region TEXT,
			release_type TEXT NOT NULL DEFAULT '',
			screenscraper_id INTEGER,
			launchbox_id INTEGER,
			igdb_id INTEGER,
			steamgriddb_id INTEGER,
			source_priority TEXT NOT NULL,
			field_sources_json TEXT NOT NULL DEFAULT '{}',
			provider_fetched_at TEXT NOT NULL DEFAULT '{}',
			updated_at INTEGER NOT NULL
		);
		CREATE TABLE rom_hashes (
			game_id INTEGER, crc32 TEXT, md5 TEXT, sha1 TEXT, rom_size INTEGER, rom_filename TEXT, source TEXT
		);
		CREATE TABLE media_blobs (
			sha256 TEXT, crc32 TEXT, md5 TEXT, sha1 TEXT, media_category TEXT, content_type TEXT, size_bytes INTEGER, created_at INTEGER, last_accessed_at INTEGER, access_count INTEGER
		);
		CREATE TABLE media_assets (
			cache_key TEXT, game_id INTEGER, provider TEXT, endpoint TEXT, provider_game_id TEXT, media_type TEXT, region TEXT, blob_sha256 TEXT, status_code INTEGER, fetched_at INTEGER, expires_at INTEGER
		);
		CREATE TABLE provider_responses (
			cache_key TEXT, provider TEXT, endpoint TEXT, output_format TEXT, status_code INTEGER, content_type TEXT, body_zstd BLOB, provider_game_id TEXT, game_id INTEGER, system_id TEXT, fetched_at INTEGER, expires_at INTEGER, last_hit_at INTEGER, hit_count INTEGER
		);
		INSERT INTO games (id, system_slug, canonical_title, release_type, source_priority, field_sources_json, updated_at)
		VALUES (1, 'snes', 'Legacy Pre009 Game', 'official', 'launchbox', '{"canonical_title":"launchbox"}', 1700000000);
	`)
	if err != nil {
		t.Fatalf("create pre009 db: %v", err)
	}
	_ = db.Close()

	archivePath := filepath.Join(dir, "pre009.tar.zst")
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("Create archive: %v", err)
	}
	zw, err := zstd.NewWriter(f)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	tw := tar.NewWriter(zw)
	manifestBytes, _ := json.Marshal(SnapshotManifest{
		FormatVersion:   SnapshotFormatVersion,
		MetadataOnly:    true,
		Redistributable: true,
	})
	if err := writeTarBytes(tw, "manifest.json", manifestBytes); err != nil {
		t.Fatalf("writeTarBytes manifest: %v", err)
	}
	if err := writeTarFile(tw, "retrocache.db", dbPath); err != nil {
		t.Fatalf("writeTarFile db: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zw.Close: %v", err)
	}
	_ = f.Close()
	return archivePath
}

func TestBackfillAgeRatingsOffline(t *testing.T) {
	ctx := context.Background()
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "backfill.db"), systems)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer store.Close()

	ssID := int64(2144)
	gid1, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:      "snes",
		CanonicalTitle:  "Super Mario World",
		ScreenScraperID: &ssID,
		Source:          "screenscraper",
	})
	if err != nil {
		t.Fatalf("UpsertGame ss: %v", err)
	}

	igdbID := int64(1070)
	gid2, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "n64",
		CanonicalTitle: "Ocarina of Time",
		IGDBID:         &igdbID,
		Source:         "igdb",
	})
	if err != nil {
		t.Fatalf("UpsertGame igdb: %v", err)
	}

	// Seed cached compressed ScreenScraper JSON response & IGDB JSON response in provider_responses.
	if err := store.PutRawResponse(ctx, &storage.RawResponse{
		CacheKey:       "ss-key-1",
		Provider:       "screenscraper",
		Endpoint:       "jeuInfos.php",
		OutputFormat:   "json",
		StatusCode:     200,
		ContentType:    "application/json",
		ProviderGameID: "2144",
		GameID:         &gid1,
		Body: []byte(`{
			"header": {"success": "true"},
			"response": {
				"jeu": {
					"id": "2144",
					"classifications": [
						{"type": "PEGI", "text": "3"},
						{"type": "ESRB", "text": "E"}
					]
				}
			}
		}`),
	}); err != nil {
		t.Fatalf("PutRawResponse ss: %v", err)
	}

	if err := store.PutRawResponse(ctx, &storage.RawResponse{
		CacheKey:       "igdb-key-1",
		Provider:       "igdb",
		Endpoint:       "games",
		OutputFormat:   "json",
		StatusCode:     200,
		ContentType:    "application/json",
		ProviderGameID: "1070",
		GameID:         &gid2,
		SystemID:       "n64",
		Body: []byte(`{
			"id": 1070,
			"name": "Ocarina of Time",
			"age_ratings": [
				{"organization": {"id": 1, "name": "ESRB"}, "rating_category": {"id": 8, "rating": "E"}},
				{"organization": {"id": 3, "name": "CERO"}, "rating_category": {"id": 13, "rating": "A"}}
			]
		}`),
	}); err != nil {
		t.Fatalf("PutRawResponse igdb: %v", err)
	}

	stats, err := BackfillAgeRatings(ctx, store, BackfillRatingsOptions{Provider: "all", BatchSize: 10}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("BackfillAgeRatings: %v", err)
	}
	if stats.ResponsesScanned != 2 || stats.RatingsFound != 2 || stats.GamesUpdated != 2 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	g1, _ := store.GetGameByID(ctx, gid1)
	if !slices.Equal(g1.AgeRatings, []string{"ESRB:E", "PEGI:3"}) || g1.FieldSources["age_ratings"] != "screenscraper" {
		t.Fatalf("g1 after backfill: ratings=%v fs=%v", g1.AgeRatings, g1.FieldSources)
	}
	g2, _ := store.GetGameByID(ctx, gid2)
	if !slices.Equal(g2.AgeRatings, []string{"CERO:A", "ESRB:E"}) || g2.FieldSources["age_ratings"] != "igdb" {
		t.Fatalf("g2 after backfill: ratings=%v fs=%v", g2.AgeRatings, g2.FieldSources)
	}

	// Second run is strictly idempotent (0 games updated, 2 skipped).
	stats2, err := BackfillAgeRatings(ctx, store, BackfillRatingsOptions{Provider: "all"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("BackfillAgeRatings 2nd run: %v", err)
	}
	if stats2.GamesUpdated != 0 || stats2.GamesSkipped != 2 {
		t.Fatalf("expected idempotent 2nd run, got %+v", stats2)
	}
}
