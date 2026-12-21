package prewarm

import (
	"archive/tar"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"
)

const (
	// SnapshotFormatVersion is the current archive schema version.
	SnapshotFormatVersion = 1

	// ScreenScraperTermsURL links to ScreenScraper's official WebAPI rules.
	ScreenScraperTermsURL = "https://www.screenscraper.fr/webapi2.php"
	// ScreenScraperLicenseURL links to ScreenScraper's data license.
	ScreenScraperLicenseURL = "https://creativecommons.org/licenses/by-nc-sa/4.0/"
	// IGDBTermsURL links to the Twitch/IGDB Developer Agreement.
	IGDBTermsURL = "https://www.twitch.tv/p/en/legal/developer-agreement/"
	// SteamGridDBTermsURL links to SteamGridDB's terms of service.
	SteamGridDBTermsURL = "https://www.steamgriddb.com/terms"
)

// RestrictedSnapshotWarning is emitted whenever a user explicitly exports restricted third-party
// API provider data (ScreenScraper, IGDB, SteamGridDB) for personal backup.
const RestrictedSnapshotWarning = `WARNING: This snapshot may include metadata/media cached from restricted third-party API providers (ScreenScraper.fr, IGDB, SteamGridDB).
Keep this archive strictly for personal backup across your own devices — DO NOT publicly redistribute it.
Review each provider's terms:
  - ScreenScraper WebAPI: ` + ScreenScraperTermsURL + ` (` + ScreenScraperLicenseURL + `)
  - IGDB / Twitch Developer Agreement: ` + IGDBTermsURL + `
  - SteamGridDB Terms: ` + SteamGridDBTermsURL

// SnapshotManifest describes the contents and redistributability of a .tar.zst snapshot.
type SnapshotManifest struct {
	FormatVersion               int            `json:"format_version"`
	RetroCacheVersion           string         `json:"retrocache_version"`
	CreatedAt                   string         `json:"created_at"`
	MetadataOnly                bool           `json:"metadata_only"`
	SourcesFilter               []string       `json:"sources_filter,omitempty"`
	MediaTypesFilter            []string       `json:"media_types_filter,omitempty"`
	ContainsRestrictedProviders []string       `json:"contains_restricted_providers,omitempty"`
	Redistributable             bool           `json:"redistributable"`
	Counts                      SnapshotCounts `json:"counts"`
}

// SnapshotCounts records item counts included in a snapshot.
type SnapshotCounts struct {
	Systems      int64 `json:"systems"`
	Games        int64 `json:"games"`
	RomHashes    int64 `json:"rom_hashes"`
	MediaBlobs   int64 `json:"media_blobs"`
	RawResponses int64 `json:"raw_responses"`
}

// SnapshotExportOptions configures snapshot export behavior.
type SnapshotExportOptions struct {
	OutputPath        string
	RetroCacheVersion string
	MetadataOnly      bool
	Sources           []string
	MediaTypes        []string
	IncludeRestricted bool
	WarningWriter     io.Writer
}

// SnapshotImportOptions configures snapshot import behavior and safety limits.
type SnapshotImportOptions struct {
	InputPath     string
	MaxDBBytes    int64 // Default 2 GiB
	MaxTotalBytes int64 // Default 10 GiB
	BatchSize     int
}

// SnapshotImportResult summarizes merged items from an imported snapshot.
type SnapshotImportResult struct {
	Manifest     SnapshotManifest `json:"manifest"`
	GamesMerged  int              `json:"games_merged"`
	GamesCreated int              `json:"games_created"`
	HashesAdded  int              `json:"hashes_added"`
	BlobsLoaded  int              `json:"blobs_loaded"`
	AssetsLinked int              `json:"assets_linked"`
	RawLoaded    int              `json:"raw_loaded"`
}

// ExportSnapshot produces a credential-free, zstd-compressed tar snapshot archive.
// By default (IncludeRestricted=false), all restricted provider rows, media, and
// restricted-attributed fields on merged games are scrubbed and VACUUMed away.
func ExportSnapshot(
	ctx context.Context,
	store *storage.Store,
	cas *storage.MediaCAS,
	flusher *storage.HitFlusher,
	opts SnapshotExportOptions,
	logger *slog.Logger,
) (*SnapshotManifest, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if strings.TrimSpace(opts.OutputPath) == "" {
		return nil, fmt.Errorf("snapshot output path is required")
	}
	if opts.RetroCacheVersion == "" {
		opts.RetroCacheVersion = "0.1.0-dev"
	}

	if opts.IncludeRestricted {
		w := opts.WarningWriter
		if w == nil {
			w = os.Stderr
		}
		_, _ = fmt.Fprintln(w, RestrictedSnapshotWarning)
	}

	if flusher != nil {
		if err := flusher.Flush(ctx); err != nil {
			return nil, fmt.Errorf("flush hits before snapshot export: %w", err)
		}
	}

	stageDir, err := os.MkdirTemp("", "retrocache-snap-export-*")
	if err != nil {
		return nil, fmt.Errorf("create snapshot temp dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	exportDBPath := filepath.Join(stageDir, "retrocache.db")
	// SQLite VACUUM INTO creates a clean, consistent snapshot without holding read locks long-term.
	if _, err := store.WriteDB().ExecContext(ctx, `VACUUM INTO ?`, exportDBPath); err != nil {
		return nil, fmt.Errorf("vacuum into export db: %w", err)
	}

	blobList, counts, restrictedPresent, err := scrubExportDB(ctx, exportDBPath, opts)
	if err != nil {
		return nil, fmt.Errorf("scrub export db: %w", err)
	}

	manifest := SnapshotManifest{
		FormatVersion:               SnapshotFormatVersion,
		RetroCacheVersion:           opts.RetroCacheVersion,
		CreatedAt:                   time.Now().UTC().Format(time.RFC3339),
		MetadataOnly:                opts.MetadataOnly,
		SourcesFilter:               opts.Sources,
		MediaTypesFilter:            opts.MediaTypes,
		ContainsRestrictedProviders: restrictedPresent,
		Redistributable:             len(restrictedPresent) == 0,
		Counts:                      counts,
	}

	outDir := filepath.Dir(opts.OutputPath)
	if outDir != "" && outDir != "." {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return nil, fmt.Errorf("create output dir %q: %w", outDir, err)
		}
	}

	tmpArchive, err := os.CreateTemp(outDir, ".retrocache-snap-*.tar.zst.tmp")
	if err != nil {
		return nil, fmt.Errorf("create temp snapshot file: %w", err)
	}
	tmpArchivePath := tmpArchive.Name()
	cleanupTmp := true
	defer func() {
		_ = tmpArchive.Close()
		if cleanupTmp {
			_ = os.Remove(tmpArchivePath)
		}
	}()

	zw, err := zstd.NewWriter(tmpArchive)
	if err != nil {
		return nil, err
	}
	zwClosed := false
	defer func() {
		if !zwClosed {
			_ = zw.Close()
		}
	}()
	tw := tar.NewWriter(zw)

	// 1. manifest.json
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeTarBytes(tw, "manifest.json", manifestBytes); err != nil {
		return nil, err
	}

	// 2. retrocache.db
	if err := writeTarFile(tw, "retrocache.db", exportDBPath); err != nil {
		return nil, err
	}

	// 3. Optional CAS media blobs
	if !opts.MetadataOnly && cas != nil {
		for _, sha := range blobList {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			f, err := cas.OpenBlob(ctx, sha)
			if err != nil {
				logger.Warn("skipping missing blob during snapshot export", "sha256", sha, "error", err)
				continue
			}
			tarName := fmt.Sprintf("blobs/%s/%s/%s", sha[0:2], sha[2:4], sha)
			writeErr := writeTarOpenFile(tw, tarName, f)
			_ = f.Close()
			if writeErr != nil {
				return nil, writeErr
			}
		}
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	zwClosed = true
	if err := zw.Close(); err != nil {
		return nil, err
	}
	if err := tmpArchive.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpArchivePath, opts.OutputPath); err != nil {
		return nil, fmt.Errorf("finalize snapshot archive: %w", err)
	}
	cleanupTmp = false
	return &manifest, nil
}

func scrubExportDB(ctx context.Context, dbPath string, opts SnapshotExportOptions) ([]string, SnapshotCounts, []string, error) {
	dsn, err := storage.SQLiteFileDSN(dbPath, "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, SnapshotCounts{}, nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, SnapshotCounts{}, nil, err
	}
	defer db.Close()

	// Always remove personal quota/thread state.
	if _, err := db.ExecContext(ctx, `DELETE FROM provider_state`); err != nil {
		return nil, SnapshotCounts{}, nil, err
	}

	// Safe-by-default restricted third-party API exclusion (derived from storage.RestrictedProviders).
	if !opts.IncludeRestricted {
		ph, args := sqlInList(storage.RestrictedProviders)
		for _, stmt := range []string{
			`DELETE FROM provider_responses WHERE provider IN (` + ph + `)`,
			`DELETE FROM media_assets WHERE provider IN (` + ph + `)`,
			`DELETE FROM rom_hashes WHERE source IN (` + ph + `)`,
		} {
			if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
				return nil, SnapshotCounts{}, nil, err
			}
		}
		if err := scrubRestrictedFieldsFromGames(ctx, db); err != nil {
			return nil, SnapshotCounts{}, nil, err
		}
	}

	// Optional --sources filter.
	if len(opts.Sources) > 0 {
		allowed := collectLowerUnique(opts.Sources, nil)
		if len(allowed) > 0 {
			if err := filterExportBySources(ctx, db, allowed); err != nil {
				return nil, SnapshotCounts{}, nil, err
			}
		}
	}

	// Optional --media-types filter (normalizing ES-DE aliases to ScreenScraper slugs).
	if len(opts.MediaTypes) > 0 && !opts.MetadataOnly {
		allowedMT := collectLowerUnique(opts.MediaTypes, config.ResolveMediaType)
		if err := deleteNotInLower(ctx, db, "media_assets", "media_type", allowedMT); err != nil {
			return nil, SnapshotCounts{}, nil, err
		}
	}

	if opts.MetadataOnly {
		if _, err := db.ExecContext(ctx, `DELETE FROM media_assets`); err != nil {
			return nil, SnapshotCounts{}, nil, err
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM media_blobs`); err != nil {
			return nil, SnapshotCounts{}, nil, err
		}
	} else {
		// Drop any media_blobs no longer referenced by media_assets.
		if _, err := db.ExecContext(ctx, `
			DELETE FROM media_blobs
			WHERE sha256 NOT IN (SELECT DISTINCT blob_sha256 FROM media_assets WHERE blob_sha256 IS NOT NULL)
		`); err != nil {
			return nil, SnapshotCounts{}, nil, err
		}
	}

	// Rebuild FTS5 index and VACUUM to physically wipe deleted restricted bytes from free pages.
	if _, err := db.ExecContext(ctx, `INSERT INTO games_fts(games_fts) VALUES('rebuild')`); err != nil {
		return nil, SnapshotCounts{}, nil, err
	}
	if _, err := db.ExecContext(ctx, `VACUUM`); err != nil {
		return nil, SnapshotCounts{}, nil, err
	}

	var counts SnapshotCounts
	_ = db.QueryRowContext(ctx, `SELECT COUNT(1) FROM systems`).Scan(&counts.Systems)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(1) FROM games`).Scan(&counts.Games)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(1) FROM rom_hashes`).Scan(&counts.RomHashes)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(1) FROM media_blobs`).Scan(&counts.MediaBlobs)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(1) FROM provider_responses`).Scan(&counts.RawResponses)

	restrictedPresent := detectRestrictedProviders(ctx, db)

	var blobs []string
	if !opts.MetadataOnly {
		rows, err := db.QueryContext(ctx, `SELECT sha256 FROM media_blobs ORDER BY sha256 ASC`)
		if err != nil {
			return nil, counts, restrictedPresent, err
		}
		for rows.Next() {
			var sha string
			if err := rows.Scan(&sha); err != nil {
				_ = rows.Close()
				return nil, counts, restrictedPresent, err
			}
			blobs = append(blobs, sha)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, counts, restrictedPresent, err
		}
		if err := rows.Close(); err != nil {
			return nil, counts, restrictedPresent, err
		}
	}

	return blobs, counts, restrictedPresent, nil
}

func scrubRestrictedFieldsFromGames(ctx context.Context, db *sql.DB) error {
	ph, args := sqlInList(storage.RestrictedProviders)
	whereParts := []string{
		`screenscraper_id IS NOT NULL`,
		`igdb_id IS NOT NULL`,
		`steamgriddb_id IS NOT NULL`,
		`source_priority IN (` + ph + `)`,
	}
	for _, p := range storage.RestrictedProviders {
		likePattern := `%"` + p + `"%`
		whereParts = append(whereParts, `field_sources_json LIKE ?`, `provider_fetched_at LIKE ?`)
		args = append(args, likePattern, likePattern)
	}

	rows, err := db.QueryContext(ctx, `
		SELECT
			id, canonical_title, alt_titles_json, alt_titles_text, description,
			COALESCE(release_date,''), COALESCE(developer,''), COALESCE(publisher,''),
			genres_json, COALESCE(players,''), rating, COALESCE(region,''), COALESCE(release_type,''),
			age_ratings_json,
			screenscraper_id, igdb_id, steamgriddb_id,
			source_priority, field_sources_json, provider_fetched_at
		FROM games
		WHERE `+strings.Join(whereParts, ` OR `), args...)
	if err != nil {
		return err
	}

	type gameRow struct {
		id             int64
		title          string
		altJSON        string
		altText        string
		desc           string
		relDate        string
		dev            string
		pub            string
		genresJSON     string
		players        string
		rating         sql.NullFloat64
		region         string
		releaseType    string
		ageRatingsJSON string
		ssID           sql.NullInt64
		igdbID         sql.NullInt64
		sgdbID         sql.NullInt64
		srcPrio        string
		fsJSON         string
		pfJSON         string
	}
	var affected []gameRow
	for rows.Next() {
		var r gameRow
		if err := rows.Scan(
			&r.id, &r.title, &r.altJSON, &r.altText, &r.desc,
			&r.relDate, &r.dev, &r.pub,
			&r.genresJSON, &r.players, &r.rating, &r.region, &r.releaseType,
			&r.ageRatingsJSON,
			&r.ssID, &r.igdbID, &r.sgdbID,
			&r.srcPrio, &r.fsJSON, &r.pfJSON,
		); err != nil {
			_ = rows.Close()
			return err
		}
		affected = append(affected, r)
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

	var altTableCount int
	_ = tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = 'game_alt_titles'`).Scan(&altTableCount)
	hasAltTitlesTable := altTableCount > 0

	for _, r := range affected {
		fs := map[string]string{}
		_ = json.Unmarshal([]byte(r.fsJSON), &fs)
		pf := map[string]int64{}
		_ = json.Unmarshal([]byte(r.pfJSON), &pf)
		for prov := range pf {
			if storage.IsRestrictedProvider(prov) {
				delete(pf, prov)
			}
		}

		clearIfRestricted := func(field string, target *string) {
			if storage.IsRestrictedProvider(fs[field]) {
				*target = ""
				delete(fs, field)
			}
		}
		clearIfRestricted("canonical_title", &r.title)
		clearIfRestricted("description", &r.desc)
		clearIfRestricted("release_date", &r.relDate)
		clearIfRestricted("developer", &r.dev)
		clearIfRestricted("publisher", &r.pub)
		clearIfRestricted("players", &r.players)
		clearIfRestricted("region", &r.region)
		if storage.IsRestrictedProvider(fs["release_type"]) || (fs["release_type"] == "" && storage.IsRestrictedProvider(r.srcPrio)) {
			r.releaseType = ""
			delete(fs, "release_type")
		}
		if storage.IsRestrictedProvider(fs["genres"]) {
			r.genresJSON = "[]"
			delete(fs, "genres")
		}
		if storage.IsRestrictedProvider(fs["age_ratings"]) || (fs["age_ratings"] == "" && storage.IsRestrictedProvider(r.srcPrio)) {
			r.ageRatingsJSON = "[]"
			delete(fs, "age_ratings")
		}
		if storage.IsRestrictedProvider(fs["rating"]) {
			r.rating = sql.NullFloat64{}
			delete(fs, "rating")
		}
		scrubbedAltTitles := false
		if storage.IsRestrictedProvider(fs["alt_titles"]) || (fs["alt_titles"] == "" && storage.IsRestrictedProvider(r.srcPrio)) {
			r.altJSON = "[]"
			r.altText = ""
			delete(fs, "alt_titles")
			scrubbedAltTitles = true
		}

		// Clear external IDs ONLY when attributed to a restricted provider (defaulting legacy
		// unattributed IDs to their restricted provider so Hasheous cross-references survive).
		clearIDIfRestricted := func(field, defaultProv string, target *sql.NullInt64) {
			if !target.Valid {
				return
			}
			owner := fs[field]
			if owner == "" {
				owner = defaultProv
			}
			if storage.IsRestrictedProvider(owner) {
				*target = sql.NullInt64{}
				delete(fs, field)
			}
		}
		clearIDIfRestricted("screenscraper_id", "screenscraper", &r.ssID)
		clearIDIfRestricted("igdb_id", "igdb", &r.igdbID)
		clearIDIfRestricted("steamgriddb_id", "steamgriddb", &r.sgdbID)

		// If canonical_title was overwritten by a restricted provider on a game with open sources,
		// fall back to a remaining open ROM filename stem before deciding to delete the row.
		if strings.TrimSpace(r.title) == "" && (len(fs) > 0 || len(pf) > 0) {
			var fallbackName string
			if err := tx.QueryRowContext(ctx, `
				SELECT COALESCE(rom_filename, '') FROM rom_hashes
				WHERE game_id = ? AND rom_filename IS NOT NULL AND rom_filename != ''
				LIMIT 1
			`, r.id).Scan(&fallbackName); err == nil && fallbackName != "" {
				r.title = fileStem(fallbackName)
			}
		}

		// Delete game if it has no open title remaining (or zero remaining open sources).
		if strings.TrimSpace(r.title) == "" || (len(fs) == 0 && len(pf) == 0) {
			if _, err := tx.ExecContext(ctx, `DELETE FROM games WHERE id = ?`, r.id); err != nil {
				return err
			}
			continue
		}

		if storage.IsRestrictedProvider(r.srcPrio) {
			r.srcPrio = highestRankOpenSource(fs, pf)
		}
		newFS, _ := json.Marshal(fs)
		newPF, _ := json.Marshal(pf)

		if scrubbedAltTitles && hasAltTitlesTable {
			if _, err := tx.ExecContext(ctx, `DELETE FROM game_alt_titles WHERE game_id = ?`, r.id); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE games SET
				canonical_title = ?, sort_title = ?, normalized_title = ?, alt_titles_json = ?, alt_titles_text = ?,
				description = ?, release_date = ?, developer = ?, publisher = ?,
				genres_json = ?, players = ?, rating = ?, region = ?, release_type = ?, age_ratings_json = ?,
				screenscraper_id = ?, igdb_id = ?, steamgriddb_id = ?,
				source_priority = ?, field_sources_json = ?, provider_fetched_at = ?
			WHERE id = ?
		`, r.title, storage.ComputeSortTitle(r.title), storage.NormalizeTitle(r.title), r.altJSON, r.altText,
			r.desc, nullEmpty(r.relDate), nullEmpty(r.dev), nullEmpty(r.pub),
			r.genresJSON, nullEmpty(r.players), r.rating, nullEmpty(r.region), r.releaseType, r.ageRatingsJSON,
			r.ssID, r.igdbID, r.sgdbID,
			r.srcPrio, string(newFS), string(newPF), r.id); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// detectRestrictedProviders inspects provenance columns in the finalized export DB to report
// which restricted third-party API providers actually remain in the archive.
func detectRestrictedProviders(ctx context.Context, db *sql.DB) []string {
	found := map[string]struct{}{}
	record := func(src string) {
		s := strings.ToLower(strings.TrimSpace(src))
		if storage.IsRestrictedProvider(s) {
			found[s] = struct{}{}
		}
	}

	scanDistinct := func(query string) {
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err == nil {
				record(s)
			}
		}
	}

	scanDistinct(`SELECT DISTINCT provider FROM provider_responses`)
	scanDistinct(`SELECT DISTINCT provider FROM media_assets`)
	scanDistinct(`SELECT DISTINCT source FROM rom_hashes`)
	scanDistinct(`SELECT DISTINCT source_priority FROM games`)

	if rows, err := db.QueryContext(ctx, `SELECT field_sources_json, provider_fetched_at FROM games`); err == nil {
		for rows.Next() {
			var fsRaw, pfRaw string
			if err := rows.Scan(&fsRaw, &pfRaw); err == nil {
				fs := map[string]string{}
				_ = json.Unmarshal([]byte(fsRaw), &fs)
				for _, v := range fs {
					record(v)
				}
				pf := map[string]int64{}
				_ = json.Unmarshal([]byte(pfRaw), &pf)
				for k := range pf {
					record(k)
				}
			}
		}
		_ = rows.Close()
	}

	if len(found) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(found))
}

func filterExportBySources(ctx context.Context, db *sql.DB, allowed []string) error {
	for _, tc := range [][2]string{
		{"provider_responses", "provider"},
		{"media_assets", "provider"},
		{"rom_hashes", "source"},
		{"games", "source_priority"},
	} {
		if err := deleteNotInLower(ctx, db, tc[0], tc[1], allowed); err != nil {
			return err
		}
	}
	return nil
}

func deleteNotInLower(ctx context.Context, db *sql.DB, table, col string, allowed []string) error {
	if len(allowed) == 0 {
		_, err := db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s`, table))
		return err
	}
	ph, args := sqlInList(allowed)
	_, err := db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM %s WHERE COALESCE(LOWER(%s), '') NOT IN (%s)`, table, col, ph),
		args...,
	)
	return err
}

func sqlInList(items []string) (string, []any) {
	ph := make([]string, len(items))
	args := make([]any, len(items))
	for i, v := range items {
		ph[i] = "?"
		args[i] = v
	}
	return strings.Join(ph, ", "), args
}

func collectLowerUnique(vals []string, transform func(string) string) []string {
	seen := make(map[string]struct{}, len(vals))
	var out []string
	for _, v := range vals {
		if transform != nil {
			v = transform(v)
		}
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" {
			continue
		}
		if _, dup := seen[v]; !dup {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}

func writeTarBytes(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{
		Name:    name,
		Mode:    0o644,
		Size:    int64(len(data)),
		ModTime: time.Now().UTC(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func writeTarFile(tw *tar.Writer, tarName, diskPath string) error {
	f, err := os.Open(diskPath)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeTarOpenFile(tw, tarName, f)
}

func writeTarOpenFile(tw *tar.Writer, tarName string, f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	hdr := &tar.Header{
		Name:    tarName,
		Mode:    0o644,
		Size:    info.Size(),
		ModTime: time.Now().UTC(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

func highestRankOpenSource(fs map[string]string, pf map[string]int64) string {
	best := ""
	bestRank := -1
	consider := func(src string) {
		s := strings.ToLower(strings.TrimSpace(src))
		if s == "" || storage.IsRestrictedProvider(s) {
			return
		}
		r := storage.SourceRank(s)
		if r > bestRank || (r == bestRank && (best == "" || s < best)) {
			best = s
			bestRank = r
		}
	}
	for _, src := range fs {
		consider(src)
	}
	for src := range pf {
		consider(src)
	}
	if best == "" {
		return "unknown"
	}
	return best
}

func nullEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}
