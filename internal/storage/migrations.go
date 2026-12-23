package storage

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

func runMigrations(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at INTEGER NOT NULL
		);
	`); err != nil {
		return err
	}

	// fs.ReadDir returns entries already sorted lexicographically by filename.
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return err
	}

	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}
		applied, err := isMigrationApplied(ctx, db, name)
		if err != nil || applied {
			if err != nil {
				return err
			}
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

func isMigrationApplied(ctx context.Context, db *sql.DB, version string) (bool, error) {
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, version).Scan(&exists); err != nil {
		return false, err
	}
	return exists > 0, nil
}

// runGoMigration executes a tracked one-time Go migration. The prepare function reads rows
// and MUST close all cursors before returning its write callback so BeginTx never deadlocks
// on the single-connection writeDB pool (SetMaxOpenConns(1)).
func runGoMigration(
	ctx context.Context,
	db *sql.DB,
	version string,
	prepare func(ctx context.Context, db *sql.DB) (func(tx *sql.Tx) error, error),
) error {
	applied, err := isMigrationApplied(ctx, db, version)
	if err != nil || applied {
		return err
	}
	applyTx, err := prepare(ctx, db)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if applyTx != nil {
		if err := applyTx(tx); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, version, time.Now().UTC().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// backfillNormalizedTitles runs a tracked one-time Go migration so pre-existing rows whose
// normalized_title predates anchored trailing-article reordering match newly imported records.
func backfillNormalizedTitles(ctx context.Context, db *sql.DB) error {
	return runGoMigration(ctx, db, "go_002_backfill_normalized_title", func(ctx context.Context, db *sql.DB) (func(*sql.Tx) error, error) {
		rows, err := db.QueryContext(ctx, `SELECT id, canonical_title, normalized_title FROM games`)
		if err != nil {
			return nil, err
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
				return nil, err
			}
			if want := NormalizeTitle(title); want != curNorm {
				updates = append(updates, fix{id: id, norm: want})
			}
		}
		rowsErr := rows.Err()
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if rowsErr != nil {
			return nil, rowsErr
		}
		if len(updates) == 0 {
			return nil, nil
		}
		return func(tx *sql.Tx) error {
			stmt, err := tx.PrepareContext(ctx, `UPDATE games SET normalized_title = ? WHERE id = ?`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, u := range updates {
				if _, err := stmt.ExecContext(ctx, u.norm, u.id); err != nil {
					return err
				}
			}
			return nil
		}, nil
	})
}

// backfillReleaseTypes runs a one-time Go migration classifying pre-existing untagged games
// from parenthetical/bracketed DAT/MAME tags in canonical_title while preserving existing
// field_sources_json entries and respecting restricted-provider provenance.
func backfillReleaseTypes(ctx context.Context, db *sql.DB) error {
	return runGoMigration(ctx, db, "go_005_backfill_release_type", func(ctx context.Context, db *sql.DB) (func(*sql.Tx) error, error) {
		rows, err := db.QueryContext(ctx, `SELECT id, canonical_title, source_priority, field_sources_json FROM games WHERE release_type = ''`)
		if err != nil {
			return nil, err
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
				return nil, err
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
			if IsRestrictedProvider(titleSrc) {
				rtSrc = titleSrc
			}
			fs["release_type"] = rtSrc
			b, _ := json.Marshal(fs)
			updates = append(updates, fix{id: id, rt: rt, fsJSON: string(b)})
		}
		rowsErr := rows.Err()
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if rowsErr != nil {
			return nil, rowsErr
		}
		if len(updates) == 0 {
			return nil, nil
		}
		return func(tx *sql.Tx) error {
			stmt, err := tx.PrepareContext(ctx, `UPDATE games SET release_type = ?, field_sources_json = ? WHERE id = ?`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, u := range updates {
				if _, err := stmt.ExecContext(ctx, u.rt, u.fsJSON, u.id); err != nil {
					return err
				}
			}
			return nil
		}, nil
	})
}

// backfillAltTitlesAndDedup runs a tracked one-time Go migration strictly after go_002 and go_005:
// (1) backfills game_alt_titles from games.alt_titles_json, and
// (2) deduplicates existing libretro-only regional orphan stubs that uniquely match a compatible
// non-libretro canonical game via game_alt_titles.
func backfillAltTitlesAndDedup(ctx context.Context, db *sql.DB) error {
	const version = "go_006_backfill_alt_titles_and_dedup"
	applied, err := isMigrationApplied(ctx, db, version)
	if err != nil || applied {
		return err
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
				fs := map[string]string{}
				_ = json.Unmarshal([]byte(curFSRaw), &fs)
				if _, err := mergeAndSyncAltTitlesTx(ctx, tx, p.targetID, p.sys, curAlts, p.orphanAlts, fs, "libretro", now); err != nil {
					return 0, err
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

// deduplicateCanonicalNormalizedTitles runs a tracked one-time Go migration consolidating
// unambiguous duplicate (system_slug, normalized_title) rows using full provenance-aware merging.
// A duplicate subset is only merged when every row in its connected compatibility component is
// pairwise compatible (clique check), preventing ambiguous bridging merges.
func deduplicateCanonicalNormalizedTitles(ctx context.Context, db *sql.DB) error {
	return runGoMigration(ctx, db, "go_010_dedup_normalized_titles", func(ctx context.Context, db *sql.DB) (func(*sql.Tx) error, error) {
		type dupKey struct {
			sys  string
			norm string
		}
		gRows, err := db.QueryContext(ctx, `
			SELECT system_slug, normalized_title
			FROM games
			WHERE normalized_title != ''
			GROUP BY system_slug, normalized_title
			HAVING COUNT(1) > 1
		`)
		if err != nil {
			return nil, err
		}
		var keys []dupKey
		for gRows.Next() {
			var k dupKey
			if err := gRows.Scan(&k.sys, &k.norm); err != nil {
				_ = gRows.Close()
				return nil, err
			}
			keys = append(keys, k)
		}
		gRowsErr := gRows.Err()
		if err := gRows.Close(); err != nil {
			return nil, err
		}
		if gRowsErr != nil {
			return nil, gRowsErr
		}
		if len(keys) == 0 {
			return nil, nil
		}

		type mergePair struct {
			survivorID int64
			loserID    int64
		}
		var plans []mergePair

		for _, k := range keys {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			rRows, err := db.QueryContext(ctx, `
				SELECT`+gameSelectColumns+`
				FROM games
				WHERE system_slug = ? AND normalized_title = ?
				ORDER BY id ASC
			`, k.sys, k.norm)
			if err != nil {
				return nil, err
			}
			var group []*Game
			for rRows.Next() {
				g, scanErr := scanGameRows(rRows)
				if scanErr != nil {
					_ = rRows.Close()
					return nil, scanErr
				}
				group = append(group, g)
			}
			rRowsErr := rRows.Err()
			if err := rRows.Close(); err != nil {
				return nil, err
			}
			if rRowsErr != nil {
				return nil, rRowsErr
			}
			if len(group) < 2 {
				continue
			}

			// Partition into connected components under canMergeCanonicalGames.
			visited := make([]bool, len(group))
			for i := range group {
				if visited[i] {
					continue
				}
				var comp []int
				queue := []int{i}
				visited[i] = true
				for len(queue) > 0 {
					cur := queue[0]
					queue = queue[1:]
					comp = append(comp, cur)
					for j := range group {
						if !visited[j] && canMergeCanonicalGames(group[cur], group[j]) {
							visited[j] = true
							queue = append(queue, j)
						}
					}
				}
				if len(comp) < 2 {
					continue
				}
				// Require every pair in the component to be mutually compatible (clique check)
				// so an unattributed bridging row never forces an ambiguous merge.
				isClique := true
				for a := 0; a < len(comp) && isClique; a++ {
					for b := a + 1; b < len(comp); b++ {
						if !canMergeCanonicalGames(group[comp[a]], group[comp[b]]) {
							isClique = false
							break
						}
					}
				}
				if !isClique {
					continue
				}
				survivorIdx := comp[0]
				for _, idx := range comp[1:] {
					if idx < survivorIdx {
						survivorIdx = idx
					}
				}
				for _, idx := range comp {
					if idx == survivorIdx {
						continue
					}
					plans = append(plans, mergePair{
						survivorID: group[survivorIdx].ID,
						loserID:    group[idx].ID,
					})
				}
			}
		}

		if len(plans) == 0 {
			return nil, nil
		}

		return func(tx *sql.Tx) error {
			now := time.Now().UTC().Unix()
			for _, p := range plans {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				survivor, err := getGameWhereQ(ctx, tx, `WHERE id = ?`, p.survivorID)
				if err != nil {
					return err
				}
				loser, err := getGameWhereQ(ctx, tx, `WHERE id = ?`, p.loserID)
				if err != nil {
					return err
				}
				if survivor == nil || loser == nil || !canMergeCanonicalGames(survivor, loser) {
					continue
				}
				if err := mergeDuplicateGameTx(ctx, tx, survivor, loser, now); err != nil {
					return err
				}
			}
			return nil
		}, nil
	})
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
