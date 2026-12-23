package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
)

func TestPostEnrichmentCollisionMerge(t *testing.T) {
	ctx := context.Background()
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, filepath.Join(t.TempDir(), "test.db"), systems)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. Seed LaunchBox row with launchbox_id=6927, official release_type, ESRB:E, and esde hash/media.
	lbID := int64(6927)
	lbGameID, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "gba",
		CanonicalTitle: "Mega Man Battle Network 3: Blue Version",
		AltTitles:      []string{"Megaman Battle Network 3 Blue"},
		Description:    "LaunchBox synopsis.",
		ReleaseType:    ReleaseTypeOfficial,
		AgeRatings:     []string{"ESRB:E"},
		LaunchBoxID:    &lbID,
		Source:         "launchbox",
		RomHashes: []RomHash{{
			CRC32:       "F29EDEF4",
			RomFilename: "Mega Man Battle Network 3 - Blue Version (USA).zip",
			Source:      "esde",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.WriteDB().ExecContext(ctx, `
		INSERT INTO media_assets (cache_key, game_id, provider, endpoint, media_type, region, status_code, fetched_at)
		VALUES ('esde-box', ?, 'esde', 'local', 'box-2D', 'unk', 404, 1700000000)
	`, lbGameID); err != nil {
		t.Fatal(err)
	}

	// 2. Seed separate Libretro stub ("Megaman" vs "Mega Man") that doesn't collide initially.
	stubID, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "gba",
		CanonicalTitle: "Megaman - Battle Network 3 - Blue Version (Europe)",
		Source:         "libretro",
		RomHashes: []RomHash{{
			CRC32:       "AAAAAAAA",
			RomFilename: "Megaman - Battle Network 3 - Blue Version (Europe).gba",
			Source:      "libretro",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if stubID == lbGameID {
		t.Fatalf("expected separate stub row before enrichment, both got %d", stubID)
	}

	// Attach a media_asset and provider_response to stubID so we verify re-homing.
	if _, err := store.WriteDB().ExecContext(ctx, `
		INSERT INTO media_assets (cache_key, game_id, provider, endpoint, provider_game_id, media_type, region, status_code, fetched_at)
		VALUES ('ss-box', ?, 'screenscraper', 'mediaJeu', '4094', 'box-2D', 'us', 404, 1700000001)
	`, stubID); err != nil {
		t.Fatal(err)
	}
	if err := store.PutRawResponse(ctx, &RawResponse{
		CacheKey:       "ss-raw-4094",
		Provider:       "screenscraper",
		Endpoint:       "jeuInfos",
		OutputFormat:   "json",
		StatusCode:     200,
		ContentType:    "application/json",
		Body:           []byte(`{"header":{"success":"true"}}`),
		ProviderGameID: "4094",
		GameID:         &stubID,
		SystemID:       "gba",
	}); err != nil {
		t.Fatal(err)
	}

	// 3. ScreenScraper matches stubID via CRC32 AAAAAAAA and updates its title to collide with lbGameID.
	ssID := int64(4094)
	returnedID, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:      "gba",
		CanonicalTitle:  "Mega Man Battle Network 3 : Blue Version",
		AltTitles:       []string{"Battle Network Rockman EXE 3 : Black"},
		Description:     "ScreenScraper synopsis.",
		ScreenScraperID: &ssID,
		Source:          "screenscraper",
		RomHashes: []RomHash{{
			CRC32:       "AAAAAAAA",
			RomFilename: "Megaman - Battle Network 3 - Blue Version (Europe).gba",
			Source:      "screenscraper",
		}},
	})
	if err != nil {
		t.Fatalf("UpsertGame enrichment failed: %v", err)
	}
	if returnedID != lbGameID {
		t.Fatalf("expected surviving lowest ID %d, got %d", lbGameID, returnedID)
	}

	// Verify loser row was deleted.
	if gone, err := store.GetGameByID(ctx, stubID); err != nil || gone != nil {
		t.Fatalf("expected stub row %d deleted, got %+v err=%v", stubID, gone, err)
	}

	// Verify survivor retains both IDs, age_ratings, alt_titles, and higher-rank description.
	survivor, err := store.GetGameByID(ctx, lbGameID)
	if err != nil || survivor == nil {
		t.Fatalf("GetGameByID survivor failed: %v", err)
	}
	if survivor.LaunchBoxID == nil || *survivor.LaunchBoxID != 6927 {
		t.Fatalf("survivor lost launchbox_id: %+v", survivor.LaunchBoxID)
	}
	if survivor.ScreenScraperID == nil || *survivor.ScreenScraperID != 4094 {
		t.Fatalf("survivor missing screenscraper_id: %+v", survivor.ScreenScraperID)
	}
	if survivor.Description != "ScreenScraper synopsis." {
		t.Fatalf("expected ScreenScraper synopsis to win, got %q", survivor.Description)
	}
	if !slices.Equal(survivor.AgeRatings, []string{"ESRB:E"}) {
		t.Fatalf("survivor lost age_ratings: %v", survivor.AgeRatings)
	}
	if !slices.Contains(survivor.AltTitles, "Battle Network Rockman EXE 3 : Black") || !slices.Contains(survivor.AltTitles, "Megaman Battle Network 3 Blue") {
		t.Fatalf("survivor missing merged alt_titles: %v", survivor.AltTitles)
	}

	// Verify child rows were re-homed to survivor.
	var hashCount, mediaCount, rawCount int
	if err := store.ReadDB().QueryRowContext(ctx, `SELECT COUNT(1) FROM rom_hashes WHERE game_id = ?`, lbGameID).Scan(&hashCount); err != nil {
		t.Fatal(err)
	}
	if hashCount < 2 {
		t.Fatalf("expected both rom_hashes on survivor, got %d", hashCount)
	}
	if err := store.ReadDB().QueryRowContext(ctx, `SELECT COUNT(1) FROM media_assets WHERE game_id = ?`, lbGameID).Scan(&mediaCount); err != nil {
		t.Fatal(err)
	}
	if mediaCount != 2 {
		t.Fatalf("expected 2 media_assets on survivor, got %d", mediaCount)
	}
	if err := store.ReadDB().QueryRowContext(ctx, `SELECT COUNT(1) FROM provider_responses WHERE game_id = ?`, lbGameID).Scan(&rawCount); err != nil {
		t.Fatal(err)
	}
	if rawCount != 1 {
		t.Fatalf("expected 1 provider_response on survivor, got %d", rawCount)
	}
}

func TestCollisionMergeGuardsConflictsAndReleaseType(t *testing.T) {
	ctx := context.Background()
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, filepath.Join(t.TempDir(), "test.db"), systems)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. Conflicting launchbox_id must NOT merge.
	lb1, lb2 := int64(1), int64(2)
	id1, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Conflict Title",
		LaunchBoxID:    &lb1,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Conflict Title",
		LaunchBoxID:    &lb2,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id1 == id2 {
		t.Fatalf("rows with conflicting launchbox_id merged into %d", id1)
	}

	// 2. Incompatible release_type (official vs rom_hack) must NOT merge even after post-enrichment title collision.
	lb3 := int64(3)
	offID, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Test World",
		ReleaseType:    ReleaseTypeOfficial,
		LaunchBoxID:    &lb3,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatal(err)
	}
	hackID, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Other Hack Name",
		ReleaseType:    ReleaseTypeROMHack,
		Source:         "libretro",
		RomHashes: []RomHash{{
			CRC32:  "BBBBBBBB",
			Source: "libretro",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Enrich hack via hash so normalized_title becomes "super test world" (colliding with official row).
	ssHack := int64(9001)
	gotHackID, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:      "snes",
		CanonicalTitle:  "Super Test World",
		ReleaseType:     ReleaseTypeROMHack,
		ScreenScraperID: &ssHack,
		Source:          "screenscraper",
		RomHashes: []RomHash{{
			CRC32:  "BBBBBBBB",
			Source: "screenscraper",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotHackID != hackID || gotHackID == offID {
		t.Fatalf("official (%d) and rom_hack (%d) rows should not merge; got %d", offID, hackID, gotHackID)
	}
}

func TestMigrationGo010DedupNormalizedTitles(t *testing.T) {
	ctx := context.Background()
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	store, err := Open(ctx, dbPath, systems)
	if err != nil {
		t.Fatal(err)
	}

	// Manually seed pre-migration duplicate state and delete go_010 marker so reopening re-runs it.
	wdb := store.WriteDB()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := wdb.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	// Unambiguous pair: (84398 lb=6927, 197536 ss=4094) -> should merge into 84398.
	exec(`INSERT INTO games (id, system_slug, canonical_title, sort_title, normalized_title, alt_titles_json, alt_titles_text, description, genres_json, release_type, age_ratings_json, launchbox_id, source_priority, field_sources_json, provider_fetched_at, updated_at)
		VALUES (84398, 'gba', 'Mega Man Battle Network 3: Blue Version', 'Mega Man Battle Network 3: Blue Version', 'mega man battle network 3 blue version', '["Megaman Battle Network 3 Blue"]', 'Megaman Battle Network 3 Blue', 'LB desc', '[]', 'official', '["ESRB:E"]', 6927, 'launchbox', '{"canonical_title":"launchbox","description":"launchbox","release_type":"launchbox","age_ratings":"launchbox","launchbox_id":"launchbox"}', '{"launchbox":100}', 100)`)
	exec(`INSERT INTO games (id, system_slug, canonical_title, sort_title, normalized_title, alt_titles_json, alt_titles_text, description, genres_json, release_type, age_ratings_json, screenscraper_id, source_priority, field_sources_json, provider_fetched_at, updated_at)
		VALUES (197536, 'gba', 'Mega Man Battle Network 3 : Blue Version', 'Mega Man Battle Network 3 : Blue Version', 'mega man battle network 3 blue version', '["Battle Network Rockman EXE 3"]', 'Battle Network Rockman EXE 3', 'SS desc', '[]', '', '[]', 4094, 'screenscraper', '{"canonical_title":"screenscraper","description":"screenscraper","screenscraper_id":"screenscraper"}', '{"screenscraper":200}', 200)`)
	exec(`INSERT INTO rom_hashes (game_id, system_slug, crc32, rom_filename, source) VALUES (84398, 'gba', 'F29EDEF4', 'mmbn3.zip', 'esde')`)
	exec(`INSERT INTO rom_hashes (game_id, system_slug, crc32, rom_filename, source) VALUES (197536, 'gba', '11223344', 'mmbn3_eu.gba', 'screenscraper')`)

	// Ambiguous 3-row group: A(lb=1), B(lb=2), C(lb=NULL) -> connected component is NOT a clique -> none merge!
	exec(`INSERT INTO games (id, system_slug, canonical_title, sort_title, normalized_title, alt_titles_json, alt_titles_text, description, genres_json, release_type, age_ratings_json, launchbox_id, source_priority, field_sources_json, provider_fetched_at, updated_at)
		VALUES (1001, 'snes', 'Ambiguous Game', 'Ambiguous Game', 'ambiguous game', '[]', '', '', '[]', 'official', '[]', 1, 'launchbox', '{"launchbox_id":"launchbox"}', '{}', 100)`)
	exec(`INSERT INTO games (id, system_slug, canonical_title, sort_title, normalized_title, alt_titles_json, alt_titles_text, description, genres_json, release_type, age_ratings_json, launchbox_id, source_priority, field_sources_json, provider_fetched_at, updated_at)
		VALUES (1002, 'snes', 'Ambiguous Game', 'Ambiguous Game', 'ambiguous game', '[]', '', '', '[]', 'official', '[]', 2, 'launchbox', '{"launchbox_id":"launchbox"}', '{}', 100)`)
	exec(`INSERT INTO games (id, system_slug, canonical_title, sort_title, normalized_title, alt_titles_json, alt_titles_text, description, genres_json, release_type, age_ratings_json, source_priority, field_sources_json, provider_fetched_at, updated_at)
		VALUES (1003, 'snes', 'Ambiguous Game', 'Ambiguous Game', 'ambiguous game', '[]', '', '', '[]', '', '[]', 'libretro', '{}', '{}', 100)`)

	exec(`DELETE FROM schema_migrations WHERE version = 'go_010_dedup_normalized_titles'`)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen -> triggers go_010_dedup_normalized_titles.
	store2, err := Open(ctx, dbPath, systems)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer store2.Close()

	mmbn, err := store2.GetGameByID(ctx, 84398)
	if err != nil || mmbn == nil {
		t.Fatalf("expected surviving 84398, got %+v err=%v", mmbn, err)
	}
	if mmbn.LaunchBoxID == nil || *mmbn.LaunchBoxID != 6927 || mmbn.ScreenScraperID == nil || *mmbn.ScreenScraperID != 4094 {
		t.Fatalf("expected both external IDs on 84398, got lb=%v ss=%v", mmbn.LaunchBoxID, mmbn.ScreenScraperID)
	}
	if !slices.Equal(mmbn.AgeRatings, []string{"ESRB:E"}) {
		t.Fatalf("expected age_ratings preserved, got %v", mmbn.AgeRatings)
	}
	if gone, err := store2.GetGameByID(ctx, 197536); err != nil || gone != nil {
		t.Fatalf("expected 197536 removed, got %+v err=%v", gone, err)
	}

	var ambCount int
	if err := store2.ReadDB().QueryRowContext(ctx, `SELECT COUNT(1) FROM games WHERE id IN (1001, 1002, 1003)`).Scan(&ambCount); err != nil {
		t.Fatal(err)
	}
	if ambCount != 3 {
		t.Fatalf("expected all 3 ambiguous rows untouched, got %d", ambCount)
	}

	// Verify idempotency: schema_migrations records go_010_dedup_normalized_titles.
	applied, err := isMigrationApplied(ctx, store2.WriteDB(), "go_010_dedup_normalized_titles")
	if err != nil || !applied {
		t.Fatalf("expected go_010_dedup_normalized_titles recorded, applied=%v err=%v", applied, err)
	}

	// Verify FTS5 integrity after merge.
	var _sql *sql.DB = store2.WriteDB()
	if _, err := _sql.ExecContext(ctx, `INSERT INTO games_fts(games_fts) VALUES('integrity-check')`); err != nil {
		t.Fatalf("FTS5 integrity check failed: %v", err)
	}
}
