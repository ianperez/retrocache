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
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"
)

func TestLaunchBoxLibretroAndSnapshotReleaseTypes(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	ctx := context.Background()
	store, err := storage.Open(ctx, filepath.Join(tmp, "src.db"), systems)
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer store.Close()

	// 1. LaunchBox XML <ReleaseType> parsing.
	lbXML := filepath.Join(tmp, "Metadata.xml")
	if err := os.WriteFile(lbXML, []byte(`<?xml version="1.0" encoding="utf-8"?>
<LaunchBox>
  <Game>
    <Name>Super Mario World</Name>
    <DatabaseID>101</DatabaseID>
    <Platform>Super Nintendo Entertainment System</Platform>
    <ReleaseType>Released</ReleaseType>
  </Game>
  <Game>
    <Name>Zelda 64: Dawn &amp; Dusk</Name>
    <DatabaseID>102</DatabaseID>
    <Platform>Nintendo 64</Platform>
    <ReleaseType>ROM Hack</ReleaseType>
  </Game>
  <Game>
    <Name>Micro Mages</Name>
    <DatabaseID>103</DatabaseID>
    <Platform>Nintendo Entertainment System</Platform>
    <ReleaseType>Homebrew</ReleaseType>
  </Game>
</LaunchBox>`), 0o644); err != nil {
		t.Fatalf("write lb xml: %v", err)
	}
	if _, err := ImportLaunchBox(ctx, store, systems, LaunchBoxOptions{FilePath: lbXML}, logger); err != nil {
		t.Fatalf("ImportLaunchBox: %v", err)
	}

	// 2. Libretro Logiqx XML: isbios="yes" + cloneof promotion (Proto clone must NOT taint retail parent).
	datPath := filepath.Join(tmp, "Nintendo - Super Nintendo Entertainment System.dat")
	if err := os.WriteFile(datPath, []byte(`<?xml version="1.0"?>
<datafile>
  <header><name>Nintendo - Super Nintendo Entertainment System</name></header>
  <machine name="snesbios" isbios="yes">
    <description>SNES System BIOS</description>
    <rom name="bios.bin" size="1024" crc="11111111"/>
  </machine>
  <game name="Chrono Trigger (USA) (Proto)" cloneof="Chrono Trigger (USA)">
    <description>Chrono Trigger (USA) (Proto)</description>
    <rom name="ct_proto.sfc" size="4096" crc="22222222"/>
  </game>
  <game name="Super Pirate World (USA) (Pirate)">
    <description>Super Pirate World (USA) (Pirate)</description>
    <rom name="pirate.sfc" size="4096" crc="33333333"/>
  </game>
</datafile>`), 0o644); err != nil {
		t.Fatalf("write dat: %v", err)
	}
	if _, err := ImportLibretro(ctx, store, systems, LibretroOptions{Path: datPath}, logger); err != nil {
		t.Fatalf("ImportLibretro: %v", err)
	}

	// Verify BIOS, cloneof non-taint, pirate, and LaunchBox types.
	biosGames, _, _ := store.ListGamesFiltered(ctx, storage.GameListFilter{ReleaseType: storage.ReleaseTypeBIOS}, 10, 0)
	if len(biosGames) != 1 || biosGames[0].CanonicalTitle != "SNES System BIOS" {
		t.Fatalf("expected 1 isbios=yes game, got %+v", biosGames)
	}
	ct, err := store.LookupGame(ctx, storage.LookupQuery{SystemSlug: "snes", CRC32: "22222222"})
	if err != nil || ct == nil || ct.ReleaseType != "" {
		t.Fatalf("expected cloneof-promoted retail Chrono Trigger with empty release_type, got %+v (err=%v)", ct, err)
	}
	pirates, _, _ := store.ListGamesFiltered(ctx, storage.GameListFilter{ReleaseType: storage.ReleaseTypeUnlicensed}, 10, 0)
	if len(pirates) != 1 || pirates[0].CanonicalTitle != "Super Pirate World (USA) (Pirate)" {
		t.Fatalf("expected 1 pirate game, got %+v", pirates)
	}

	// 3. Add an IGDB-sourced game + an open game whose release_type & alt_titles came from IGDB -> export scrubbed snapshot (must NOT hit NOT NULL error and must scrub game_alt_titles!).
	igdbID := int64(555)
	if _, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Chrono Trigger (USA)",
		AltTitles:      []string{"IGDB Restricted Alt Title"},
		IGDBID:         &igdbID,
		ReleaseType:    storage.ReleaseTypeOfficial,
		Source:         "igdb",
	}); err != nil {
		t.Fatalf("merge igdb onto chrono trigger: %v", err)
	}

	cas, err := storage.NewMediaCAS(store, filepath.Join(tmp, "media"), logger)
	if err != nil {
		t.Fatalf("NewMediaCAS: %v", err)
	}
	flusher := storage.NewHitFlusher(store, logger)
	snapPath := filepath.Join(tmp, "clean.tar.zst")
	if _, err := ExportSnapshot(ctx, store, cas, flusher, SnapshotExportOptions{
		OutputPath:        snapPath,
		RetroCacheVersion: "0.2.0-test",
		MetadataOnly:      true,
		IncludeRestricted: false,
	}, logger); err != nil {
		t.Fatalf("ExportSnapshot (scrubbed) failed: %v", err)
	}

	// Import scrubbed snapshot into fresh DB: LaunchBox ROM Hack survives, IGDB release_type & restricted alt_titles on Chrono Trigger were scrubbed (including game_alt_titles!).
	dstStore, err := storage.Open(ctx, filepath.Join(tmp, "dst.db"), systems)
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	defer dstStore.Close()
	dstCAS, _ := storage.NewMediaCAS(dstStore, filepath.Join(tmp, "dst-media"), logger)
	if _, err := ImportSnapshot(ctx, dstStore, dstCAS, SnapshotImportOptions{InputPath: snapPath}, logger); err != nil {
		t.Fatalf("ImportSnapshot failed: %v", err)
	}

	hacks, _, _ := dstStore.ListGamesFiltered(ctx, storage.GameListFilter{ReleaseType: storage.ReleaseTypeROMHack}, 10, 0)
	if len(hacks) != 1 || hacks[0].CanonicalTitle != "Zelda 64: Dawn & Dusk" {
		t.Fatalf("expected LaunchBox ROM Hack preserved across snapshot, got %+v", hacks)
	}
	ctDst, _ := dstStore.LookupGame(ctx, storage.LookupQuery{SystemSlug: "snes", CRC32: "22222222"})
	if ctDst == nil || ctDst.ReleaseType != "" || len(ctDst.AltTitles) != 0 {
		t.Fatalf("expected IGDB-sourced release_type and alt_titles scrubbed in snapshot, got %+v", ctDst)
	}
	// Also inspect the snapshot archive's game_alt_titles table directly to ensure zero restricted alt titles leaked.
	if gotRestricted := countSnapshotAltTitles(t, snapPath, "igdb restricted alt title"); gotRestricted != 0 {
		t.Fatalf("expected 0 restricted alt_titles rows in exported snapshot game_alt_titles, got %d", gotRestricted)
	}

	// 4. Backward-compatibility: import a simulated pre-005 snapshot (games table WITHOUT release_type column).
	pre005Snap := buildPre005Snapshot(t, tmp)
	preDst, err := storage.Open(ctx, filepath.Join(tmp, "pre-dst.db"), systems)
	if err != nil {
		t.Fatalf("Open pre-dst: %v", err)
	}
	defer preDst.Close()
	preCAS, _ := storage.NewMediaCAS(preDst, filepath.Join(tmp, "pre-dst-media"), logger)
	if _, err := ImportSnapshot(ctx, preDst, preCAS, SnapshotImportOptions{InputPath: pre005Snap}, logger); err != nil {
		t.Fatalf("ImportSnapshot pre-005 failed: %v", err)
	}
	preHacks, _, _ := preDst.ListGamesFiltered(ctx, storage.GameListFilter{ReleaseType: storage.ReleaseTypeROMHack}, 10, 0)
	if len(preHacks) != 1 || preHacks[0].CanonicalTitle != "Super Mario World (Hack)" {
		t.Fatalf("expected pre-005 libretro hack inferred on import, got %+v", preHacks)
	}
}

func buildPre005Snapshot(t *testing.T, dir string) string {
	t.Helper()
	dbFile := filepath.Join(dir, "pre005.db")
	db, err := sql.Open("sqlite", dbFile)
	if err != nil {
		t.Fatalf("open pre005 db: %v", err)
	}
	_, err = db.Exec(`
		CREATE TABLE systems (slug TEXT PRIMARY KEY, display_name TEXT NOT NULL, screenscraper_id INTEGER, libretro_name TEXT, launchbox_platform TEXT, igdb_platform_id INTEGER);
		CREATE TABLE games (
			id INTEGER PRIMARY KEY AUTOINCREMENT, system_slug TEXT NOT NULL, canonical_title TEXT NOT NULL,
			normalized_title TEXT NOT NULL, alt_titles_json TEXT NOT NULL DEFAULT '[]', alt_titles_text TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '', release_date TEXT, developer TEXT, publisher TEXT,
			genres_json TEXT NOT NULL DEFAULT '[]', players TEXT, rating REAL, region TEXT,
			screenscraper_id INTEGER, launchbox_id INTEGER, igdb_id INTEGER, steamgriddb_id INTEGER,
			source_priority TEXT NOT NULL, field_sources_json TEXT NOT NULL DEFAULT '{}', provider_fetched_at TEXT NOT NULL DEFAULT '{}', updated_at INTEGER NOT NULL
		);
		CREATE TABLE rom_hashes (id INTEGER PRIMARY KEY AUTOINCREMENT, game_id INTEGER NOT NULL, system_slug TEXT NOT NULL, crc32 TEXT, md5 TEXT, sha1 TEXT, rom_size INTEGER, rom_filename TEXT, source TEXT NOT NULL);
		CREATE TABLE media_blobs (sha256 TEXT PRIMARY KEY, crc32 TEXT NOT NULL, md5 TEXT NOT NULL, sha1 TEXT NOT NULL, media_category TEXT NOT NULL, content_type TEXT NOT NULL, size_bytes INTEGER NOT NULL, created_at INTEGER NOT NULL, last_accessed_at INTEGER NOT NULL, access_count INTEGER NOT NULL DEFAULT 1);
		CREATE TABLE media_assets (cache_key TEXT PRIMARY KEY, game_id INTEGER, provider TEXT NOT NULL, endpoint TEXT NOT NULL, provider_game_id TEXT, media_type TEXT NOT NULL, region TEXT, blob_sha256 TEXT, status_code INTEGER NOT NULL, fetched_at INTEGER NOT NULL, expires_at INTEGER);
		INSERT INTO systems(slug, display_name) VALUES ('snes', 'Super Nintendo');
		INSERT INTO games(system_slug, canonical_title, normalized_title, source_priority, field_sources_json, updated_at)
		VALUES ('snes', 'Super Mario World (Hack)', 'super mario world', 'libretro', '{"canonical_title":"libretro"}', 100);
	`)
	if err != nil {
		_ = db.Close()
		t.Fatalf("init pre005 schema: %v", err)
	}
	_ = db.Close()

	dbBytes, err := os.ReadFile(dbFile)
	if err != nil {
		t.Fatalf("read pre005 db: %v", err)
	}
	manifestBytes, _ := json.Marshal(SnapshotManifest{
		FormatVersion: SnapshotFormatVersion,
		Redistributable: true,
		MetadataOnly:  true,
	})

	outPath := filepath.Join(dir, "pre005.tar.zst")
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatalf("create pre005 tar.zst: %v", err)
	}
	zw, _ := zstd.NewWriter(f)
	tw := tar.NewWriter(zw)
	writeEntry := func(name string, data []byte) {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))})
		_, _ = tw.Write(data)
	}
	writeEntry("manifest.json", manifestBytes)
	writeEntry("retrocache.db", dbBytes)
	_ = tw.Close()
	_ = zw.Close()
	_ = f.Close()
	return outPath
}

func countSnapshotAltTitles(t *testing.T, snapPath, normTitle string) int {
	t.Helper()
	f, err := os.Open(snapPath)
	if err != nil {
		t.Fatalf("open snapshot %q: %v", snapPath, err)
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		t.Fatalf("zstd reader: %v", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	tmpDB := filepath.Join(t.TempDir(), "inspected.db")
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		if hdr.Name == "retrocache.db" {
			data, err := io.ReadAll(tr)
			if err != nil {
				t.Fatalf("read db from tar: %v", err)
			}
			if err := os.WriteFile(tmpDB, data, 0o600); err != nil {
				t.Fatalf("write tmp db: %v", err)
			}
			break
		}
	}
	db, err := sql.Open("sqlite", tmpDB)
	if err != nil {
		t.Fatalf("open inspected db: %v", err)
	}
	defer db.Close()
	var cnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM game_alt_titles WHERE normalized_title = ?`, normTitle).Scan(&cnt); err != nil {
		t.Fatalf("query game_alt_titles: %v", err)
	}
	return cnt
}
