package storage

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store manages the SQLite write and read connection pools and schema lifecycle.
type Store struct {
	writeDB *sql.DB
	readDB  *sql.DB
	dbPath  string
}

// SQLiteFileDSN constructs a properly escaped SQLite file: URI DSN from a filesystem path.
// It handles :memory: (using shared cache so read/write pools share one DB) and pre-formatted
// file: URIs, and resolves relative paths to absolute paths before percent-encoding ?, #, %, and spaces.
func SQLiteFileDSN(dbPath, rawQuery string) (string, error) {
	if dbPath == ":memory:" {
		if rawQuery == "" {
			return "file::memory:?cache=shared", nil
		}
		return "file::memory:?cache=shared&" + rawQuery, nil
	}
	if strings.HasPrefix(dbPath, "file:") {
		if rawQuery == "" {
			return dbPath, nil
		}
		if strings.Contains(dbPath, "?") {
			return dbPath + "&" + rawQuery, nil
		}
		return dbPath + "?" + rawQuery, nil
	}
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("resolve sqlite db path %q: %w", dbPath, err)
	}
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: rawQuery,
	}
	return u.String(), nil
}

// Open initializes SQLite with WAL mode on the single-connection write pool,
// executes embedded SQL migrations, seeds curated systems, and opens a
// dedicated query_only read pool for lock-free concurrent reads.
func Open(ctx context.Context, dbPath string, systems *config.SystemRegistry) (*Store, error) {
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create db dir %q: %w", dir, err)
			}
		}
	}

	writeDSN, err := SQLiteFileDSN(dbPath, "_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	writeDB, err := sql.Open("sqlite", writeDSN)
	if err != nil {
		return nil, fmt.Errorf("open write sqlite pool: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	writeDB.SetConnMaxLifetime(0)

	if err := writeDB.PingContext(ctx); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("ping write sqlite pool: %w", err)
	}

	if err := runMigrations(ctx, writeDB); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}

	if err := backfillNormalizedTitles(ctx, writeDB); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("backfill normalized titles: %w", err)
	}

	if err := backfillReleaseTypes(ctx, writeDB); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("backfill release types: %w", err)
	}

	if err := backfillAltTitlesAndDedup(ctx, writeDB); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("backfill alt titles and dedup: %w", err)
	}

	if systems != nil {
		if err := seedSystems(ctx, writeDB, systems); err != nil {
			_ = writeDB.Close()
			return nil, fmt.Errorf("seed systems: %w", err)
		}
	}

	// Open read pool AFTER migrations & WAL activation. Omit journal_mode(WAL) on query_only(1)
	// connections because WAL is already persisted in the DB header by writeDB.
	readDSN, err := SQLiteFileDSN(dbPath, "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=query_only(1)")
	if err != nil {
		_ = writeDB.Close()
		return nil, err
	}
	readDB, err := sql.Open("sqlite", readDSN)
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("open read sqlite pool: %w", err)
	}
	readDB.SetMaxOpenConns(4)
	readDB.SetMaxIdleConns(4)
	readDB.SetConnMaxLifetime(0)

	if err := readDB.PingContext(ctx); err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		return nil, fmt.Errorf("ping read sqlite pool: %w", err)
	}

	return &Store{
		writeDB: writeDB,
		readDB:  readDB,
		dbPath:  dbPath,
	}, nil
}

// Close shuts down the read pool first, then the write pool.
func (s *Store) Close() error {
	var firstErr error
	if s.readDB != nil {
		if err := s.readDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.writeDB != nil {
		if err := s.writeDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Ping verifies both SQLite pools are responsive.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.readDB.PingContext(ctx); err != nil {
		return err
	}
	return s.writeDB.PingContext(ctx)
}

// ReadDB exposes the read-only pool for read transactions.
func (s *Store) ReadDB() *sql.DB { return s.readDB }

// WriteDB exposes the single-writer pool for serialized writes.
func (s *Store) WriteDB() *sql.DB { return s.writeDB }

func runMigrations(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at INTEGER NOT NULL
		);
	`); err != nil {
		return err
	}

	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		var exists int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, name).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		sqlBytes, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, name, time.Now().UTC().Unix()); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// backfillNormalizedTitles runs a tracked one-time Go migration so pre-existing rows whose
// normalized_title predates anchored trailing-article reordering match newly imported records.
func backfillNormalizedTitles(ctx context.Context, db *sql.DB) error {
	const version = "go_002_backfill_normalized_title"
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, version).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return nil
	}

	rows, err := db.QueryContext(ctx, `SELECT id, canonical_title, normalized_title FROM games`)
	if err != nil {
		return err
	}
	type fix struct {
		id   int64
		norm string
	}
	var updates []fix
	for rows.Next() {
		var id int64
		var title, curNorm string
		if err := rows.Scan(&id, &title, &curNorm); err != nil {
			_ = rows.Close()
			return err
		}
		if want := NormalizeTitle(title); want != curNorm {
			updates = append(updates, fix{id: id, norm: want})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(updates) > 0 {
		stmt, err := tx.PrepareContext(ctx, `UPDATE games SET normalized_title = ? WHERE id = ?`)
		if err != nil {
			return err
		}
		for _, u := range updates {
			if _, err := stmt.ExecContext(ctx, u.norm, u.id); err != nil {
				_ = stmt.Close()
				return err
			}
		}
		_ = stmt.Close()
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, version, time.Now().UTC().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// backfillReleaseTypes runs a one-time Go migration classifying pre-existing untagged games
// from parenthetical/bracketed DAT/MAME tags in canonical_title while preserving existing
// field_sources_json entries and respecting restricted-provider provenance.
func backfillReleaseTypes(ctx context.Context, db *sql.DB) error {
	const version = "go_005_backfill_release_type"
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, version).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return nil
	}

	rows, err := db.QueryContext(ctx, `SELECT id, canonical_title, source_priority, field_sources_json FROM games WHERE release_type = ''`)
	if err != nil {
		return err
	}
	type fix struct {
		id     int64
		rt     string
		fsJSON string
	}
	var updates []fix
	for rows.Next() {
		var id int64
		var title, srcPrio, fsRaw string
		if err := rows.Scan(&id, &title, &srcPrio, &fsRaw); err != nil {
			_ = rows.Close()
			return err
		}
		rt := InferReleaseTypeFromTitle(title)
		if rt == "" {
			continue
		}
		fs := map[string]string{}
		if strings.TrimSpace(fsRaw) != "" {
			_ = json.Unmarshal([]byte(fsRaw), &fs)
		}
		titleSrc := strings.TrimSpace(fs["canonical_title"])
		if titleSrc == "" {
			titleSrc = strings.TrimSpace(srcPrio)
		}
		rtSrc := "libretro"
		if isRestrictedSource(titleSrc) {
			rtSrc = titleSrc
		}
		fs["release_type"] = rtSrc
		b, _ := json.Marshal(fs)
		updates = append(updates, fix{id: id, rt: rt, fsJSON: string(b)})
	}
	rowsErr := rows.Err()
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if rowsErr != nil {
		return rowsErr
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(updates) > 0 {
		stmt, err := tx.PrepareContext(ctx, `UPDATE games SET release_type = ?, field_sources_json = ? WHERE id = ?`)
		if err != nil {
			return err
		}
		for _, u := range updates {
			if _, err := stmt.ExecContext(ctx, u.rt, u.fsJSON, u.id); err != nil {
				_ = stmt.Close()
				return err
			}
		}
		_ = stmt.Close()
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, version, time.Now().UTC().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// backfillAltTitlesAndDedup runs a tracked one-time Go migration strictly after go_002 and go_005:
// (1) backfills game_alt_titles from games.alt_titles_json, and
// (2) deduplicates existing libretro-only regional orphan stubs that uniquely match a compatible
// non-libretro canonical game via game_alt_titles.
func backfillAltTitlesAndDedup(ctx context.Context, db *sql.DB) error {
	const version = "go_006_backfill_alt_titles_and_dedup"
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, version).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return nil
	}

	// Phase 1: read all games with alt_titles_json, close cursor BEFORE BeginTx (SetMaxOpenConns(1)).
	rows, err := db.QueryContext(ctx, `SELECT id, system_slug, alt_titles_json FROM games WHERE alt_titles_json != '' AND alt_titles_json != '[]'`)
	if err != nil {
		return err
	}
	type altEntry struct {
		gameID int64
		sys    string
		norm   string
	}
	var entries []altEntry
	for rows.Next() {
		var gid int64
		var sys, raw string
		if err := rows.Scan(&gid, &sys, &raw); err != nil {
			_ = rows.Close()
			return err
		}
		var alts []string
		if err := json.Unmarshal([]byte(raw), &alts); err != nil {
			continue
		}
		for _, a := range alts {
			if nt := NormalizeTitle(a); nt != "" {
				entries = append(entries, altEntry{gameID: gid, sys: sys, norm: nt})
			}
		}
	}
	rowsErr := rows.Err()
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if rowsErr != nil {
		return rowsErr
	}

	if len(entries) > 0 {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO game_alt_titles (game_id, system_slug, normalized_title) VALUES (?, ?, ?)`)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		for _, e := range entries {
			if _, err := stmt.ExecContext(ctx, e.gameID, e.sys, e.norm); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return err
			}
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	// Phase 2: deduplicate existing libretro-only regional orphans against game_alt_titles.
	if _, err := deduplicateLibretroOrphansByAltTitles(ctx, db, nil); err != nil {
		return err
	}

	_, err = db.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, version, time.Now().UTC().Unix())
	return err
}

// DeduplicateLibretroOrphansByAltTitles merges libretro-only orphan rows whose (system_slug, normalized_title)
// uniquely matches a compatible non-libretro canonical game in game_alt_titles, re-homing rom_hashes,
// media_assets, provider_responses, and any orphan alt_titles before removing the duplicate stub.
func (s *Store) DeduplicateLibretroOrphansByAltTitles(ctx context.Context) (int, error) {
	return deduplicateLibretroOrphansByAltTitles(ctx, s.writeDB, nil)
}

func deduplicateLibretroOrphansByAltTitles(ctx context.Context, db *sql.DB, targetFilter map[int64]struct{}) (int, error) {
	type altKey struct {
		sys  string
		norm string
	}
	type targetMeta struct {
		id           int64
		sys          string
		title        string
		releaseType  string
		sourcePrio   string
		fieldSources map[string]string
	}

	// 1. Load non-libretro alt-title targets into memory; close cursor before subsequent queries/tx.
	tRows, err := db.QueryContext(ctx, `
		SELECT a.system_slug, a.normalized_title, g.id, g.canonical_title, COALESCE(g.release_type,''), g.source_priority, g.field_sources_json
		FROM game_alt_titles a
		JOIN games g ON g.id = a.game_id
		WHERE LOWER(g.source_priority) != 'libretro'
	`)
	if err != nil {
		return 0, err
	}
	targetMap := make(map[altKey][]targetMeta)
	seenKeyTarget := make(map[string]struct{})
	for tRows.Next() {
		var k altKey
		var tm targetMeta
		var fsRaw string
		if err := tRows.Scan(&k.sys, &k.norm, &tm.id, &tm.title, &tm.releaseType, &tm.sourcePrio, &fsRaw); err != nil {
			_ = tRows.Close()
			return 0, err
		}
		if k.norm == "" {
			continue
		}
		dedupKey := fmt.Sprintf("%s|%s|%d", k.sys, k.norm, tm.id)
		if _, dup := seenKeyTarget[dedupKey]; dup {
			continue
		}
		seenKeyTarget[dedupKey] = struct{}{}
		tm.sys = k.sys
		tm.fieldSources = map[string]string{}
		if strings.TrimSpace(fsRaw) != "" {
			_ = json.Unmarshal([]byte(fsRaw), &tm.fieldSources)
		}
		targetMap[k] = append(targetMap[k], tm)
	}
	tRowsErr := tRows.Err()
	if err := tRows.Close(); err != nil {
		return 0, err
	}
	if tRowsErr != nil {
		return 0, tRowsErr
	}
	if len(targetMap) == 0 {
		return 0, nil
	}

	// 2. Scan libretro-only orphan candidates; close cursor BEFORE BeginTx.
	oRows, err := db.QueryContext(ctx, `
		SELECT id, system_slug, canonical_title, normalized_title, COALESCE(release_type,''), alt_titles_json
		FROM games
		WHERE LOWER(source_priority) = 'libretro'
		  AND screenscraper_id IS NULL
		  AND launchbox_id IS NULL
		  AND igdb_id IS NULL
		  AND steamgriddb_id IS NULL
	`)
	if err != nil {
		return 0, err
	}
	type mergePlan struct {
		orphanID   int64
		targetID   int64
		sys        string
		orphanAlts []string
	}
	var plans []mergePlan
	for oRows.Next() {
		var oid int64
		var sys, title, norm, rt, altRaw string
		if err := oRows.Scan(&oid, &sys, &title, &norm, &rt, &altRaw); err != nil {
			_ = oRows.Close()
			return 0, err
		}
		if norm == "" {
			continue
		}
		cands := targetMap[altKey{sys: sys, norm: norm}]
		if len(cands) == 0 {
			continue
		}
		in := UpsertGameInput{
			SystemSlug:     sys,
			CanonicalTitle: title,
			ReleaseType:    rt,
			Source:         "libretro",
		}
		var compat []targetMeta
		for _, c := range cands {
			if c.id == oid {
				continue
			}
			candGame := &Game{
				ID:             c.id,
				SystemSlug:     c.sys,
				CanonicalTitle: c.title,
				ReleaseType:    c.releaseType,
				SourcePriority: c.sourcePrio,
				FieldSources:   c.fieldSources,
			}
			if isReleaseTypeCompatibleForTitleMerge(candGame, in, rt, true) {
				compat = append(compat, c)
			}
		}
		// Strictly require an unambiguous single compatible target across the entire system.
		if len(compat) != 1 {
			continue
		}
		if len(targetFilter) > 0 {
			if _, ok := targetFilter[compat[0].id]; !ok {
				continue
			}
		}
		var oAlts []string
		if strings.TrimSpace(altRaw) != "" && altRaw != "[]" {
			_ = json.Unmarshal([]byte(altRaw), &oAlts)
		}
		plans = append(plans, mergePlan{
			orphanID:   oid,
			targetID:   compat[0].id,
			sys:        sys,
			orphanAlts: oAlts,
		})
	}
	oRowsErr := oRows.Err()
	if err := oRows.Close(); err != nil {
		return 0, err
	}
	if oRowsErr != nil {
		return 0, oRowsErr
	}
	if len(plans) == 0 {
		return 0, nil
	}

	// 3. Execute all re-homes and orphan deletions atomically.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC().Unix()
	mergedCount := 0
	for _, p := range plans {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		// Preserve any alt_titles carried by the orphan (e.g. Parent-Clone DAT cloneof names).
		if len(p.orphanAlts) > 0 {
			var curAltRaw, curFSRaw string
			if err := tx.QueryRowContext(ctx, `SELECT alt_titles_json, field_sources_json FROM games WHERE id = ?`, p.targetID).Scan(&curAltRaw, &curFSRaw); err == nil {
				var curAlts []string
				_ = json.Unmarshal([]byte(curAltRaw), &curAlts)
				mergedAlts := dedupeStrings(append(curAlts, p.orphanAlts...))
				if len(mergedAlts) > len(curAlts) {
					altJSON, _ := json.Marshal(mergedAlts)
					altText := strings.Join(mergedAlts, "\n")
					fs := map[string]string{}
					_ = json.Unmarshal([]byte(curFSRaw), &fs)
					if fs["alt_titles"] == "" {
						fs["alt_titles"] = "libretro"
					}
					fsJSON, _ := json.Marshal(fs)
					if _, err := tx.ExecContext(ctx, `UPDATE games SET alt_titles_json = ?, alt_titles_text = ?, field_sources_json = ?, updated_at = ? WHERE id = ?`,
						string(altJSON), altText, string(fsJSON), now, p.targetID); err != nil {
						return 0, err
					}
					if err := syncGameAltTitlesTx(ctx, tx, p.targetID, p.sys, mergedAlts); err != nil {
						return 0, err
					}
				}
			}
		}

		// Re-home rom_hashes safely without violating uq_rom_hashes_dedup.
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO rom_hashes (game_id, system_slug, crc32, md5, sha1, rom_size, rom_filename, source)
			SELECT ?, system_slug, crc32, md5, sha1, rom_size, rom_filename, source
			FROM rom_hashes WHERE game_id = ?
		`, p.targetID, p.orphanID); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM rom_hashes WHERE game_id = ?`, p.orphanID); err != nil {
			return 0, err
		}

		// Re-home media_assets and provider_responses BEFORE deleting orphan (ON DELETE SET NULL).
		if _, err := tx.ExecContext(ctx, `UPDATE media_assets SET game_id = ? WHERE game_id = ?`, p.targetID, p.orphanID); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE provider_responses SET game_id = ? WHERE game_id = ?`, p.targetID, p.orphanID); err != nil {
			return 0, err
		}

		// Delete duplicate orphan (cascades game_alt_titles and updates games_fts via trigger).
		if _, err := tx.ExecContext(ctx, `DELETE FROM games WHERE id = ?`, p.orphanID); err != nil {
			return 0, err
		}
		mergedCount++
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return mergedCount, nil
}

func seedSystems(ctx context.Context, db *sql.DB, reg *config.SystemRegistry) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO systems (slug, display_name, screenscraper_id, libretro_name, launchbox_platform, igdb_platform_id)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(slug) DO UPDATE SET
			display_name = excluded.display_name,
			screenscraper_id = COALESCE(excluded.screenscraper_id, systems.screenscraper_id),
			libretro_name = COALESCE(excluded.libretro_name, systems.libretro_name),
			launchbox_platform = COALESCE(excluded.launchbox_platform, systems.launchbox_platform),
			igdb_platform_id = COALESCE(excluded.igdb_platform_id, systems.igdb_platform_id)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, sys := range reg.All() {
		var ssID any
		if sys.ScreenScraperID > 0 {
			ssID = sys.ScreenScraperID
			// Clear any stale screenscraper_id owned by another slug (e.g. an auto-provisioned
			// "ss-<id>" row on an existing DB) so seeding never fails on the UNIQUE constraint.
			if _, err := tx.ExecContext(ctx, `UPDATE systems SET screenscraper_id = NULL WHERE screenscraper_id = ? AND slug != ?`, sys.ScreenScraperID, sys.Slug); err != nil {
				return fmt.Errorf("clear conflicting screenscraper_id %d for %q: %w", sys.ScreenScraperID, sys.Slug, err)
			}
		}
		var igdbID any
		if sys.IGDBPlatformID > 0 {
			igdbID = sys.IGDBPlatformID
		}
		var lrName any
		if len(sys.LibretroNames) > 0 {
			lrName = sys.LibretroNames[0]
		}
		var lbName any
		if len(sys.LaunchBoxPlatforms) > 0 {
			lbName = sys.LaunchBoxPlatforms[0]
		}
		if _, err := stmt.ExecContext(ctx, sys.Slug, sys.DisplayName, ssID, lrName, lbName, igdbID); err != nil {
			return fmt.Errorf("seed system %q: %w", sys.Slug, err)
		}
	}
	return tx.Commit()
}
