package prewarm

import (
	"archive/tar"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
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

var snapshotBlobPathRe = regexp.MustCompile(`^blobs/([0-9a-f]{2})/([0-9a-f]{2})/([0-9a-f]{64})$`)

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
// By default (IncludeScreenScraper=false), all ScreenScraper-sourced rows, media, and
// ScreenScraper-attributed fields on merged games are scrubbed and VACUUMed away.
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
			info, statErr := f.Stat()
			if statErr != nil {
				_ = f.Close()
				continue
			}
			tarName := fmt.Sprintf("blobs/%s/%s/%s", sha[0:2], sha[2:4], sha)
			hdr := &tar.Header{
				Name:    tarName,
				Mode:    0o644,
				Size:    info.Size(),
				ModTime: time.Now().UTC(),
			}
			if err := tw.WriteHeader(hdr); err != nil {
				_ = f.Close()
				return nil, err
			}
			if _, err := io.Copy(tw, f); err != nil {
				_ = f.Close()
				return nil, err
			}
			_ = f.Close()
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

	// Safe-by-default restricted third-party API exclusion (screenscraper, igdb, steamgriddb).
	if !opts.IncludeRestricted {
		if _, err := db.ExecContext(ctx, `DELETE FROM provider_responses WHERE provider IN ('screenscraper', 'igdb', 'steamgriddb')`); err != nil {
			return nil, SnapshotCounts{}, nil, err
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM media_assets WHERE provider IN ('screenscraper', 'igdb', 'steamgriddb')`); err != nil {
			return nil, SnapshotCounts{}, nil, err
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM rom_hashes WHERE source IN ('screenscraper', 'igdb', 'steamgriddb')`); err != nil {
			return nil, SnapshotCounts{}, nil, err
		}
		if err := scrubRestrictedFieldsFromGames(ctx, db); err != nil {
			return nil, SnapshotCounts{}, nil, err
		}
	}

	// Optional --sources filter.
	if len(opts.Sources) > 0 {
		allowed := make(map[string]bool, len(opts.Sources))
		for _, s := range opts.Sources {
			s = strings.ToLower(strings.TrimSpace(s))
			if s != "" {
				allowed[s] = true
			}
		}
		if len(allowed) > 0 {
			if err := filterExportBySources(ctx, db, allowed); err != nil {
				return nil, SnapshotCounts{}, nil, err
			}
		}
	}

	// Optional --media-types filter (normalizing ES-DE aliases to ScreenScraper slugs).
	if len(opts.MediaTypes) > 0 && !opts.MetadataOnly {
		allowedMT := make(map[string]bool, len(opts.MediaTypes))
		for _, mt := range opts.MediaTypes {
			resolved := strings.ToLower(config.ResolveMediaType(mt))
			if resolved != "" {
				allowedMT[resolved] = true
			}
		}
		rows, err := db.QueryContext(ctx, `SELECT cache_key, media_type FROM media_assets`)
		if err != nil {
			return nil, SnapshotCounts{}, nil, err
		}
		var toDelete []string
		for rows.Next() {
			var ck, mt string
			if err := rows.Scan(&ck, &mt); err != nil {
				_ = rows.Close()
				return nil, SnapshotCounts{}, nil, err
			}
			if !allowedMT[strings.ToLower(mt)] {
				toDelete = append(toDelete, ck)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, SnapshotCounts{}, nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, SnapshotCounts{}, nil, err
		}
		for _, ck := range toDelete {
			_, _ = db.ExecContext(ctx, `DELETE FROM media_assets WHERE cache_key = ?`, ck)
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
	rows, err := db.QueryContext(ctx, `
		SELECT
			id, canonical_title, alt_titles_json, alt_titles_text, description,
			COALESCE(release_date,''), COALESCE(developer,''), COALESCE(publisher,''),
			genres_json, COALESCE(players,''), rating, COALESCE(region,''), COALESCE(release_type,''),
			screenscraper_id, igdb_id, steamgriddb_id,
			source_priority, field_sources_json, provider_fetched_at
		FROM games
		WHERE screenscraper_id IS NOT NULL
		   OR igdb_id IS NOT NULL
		   OR steamgriddb_id IS NOT NULL
		   OR source_priority IN ('screenscraper', 'igdb', 'steamgriddb')
		   OR field_sources_json LIKE '%"screenscraper"%'
		   OR field_sources_json LIKE '%"igdb"%'
		   OR field_sources_json LIKE '%"steamgriddb"%'
		   OR provider_fetched_at LIKE '%"screenscraper"%'
		   OR provider_fetched_at LIKE '%"igdb"%'
		   OR provider_fetched_at LIKE '%"steamgriddb"%'
	`)
	if err != nil {
		return err
	}

	type gameRow struct {
		id         int64
		title      string
		altJSON    string
		altText    string
		desc       string
		relDate    string
		dev        string
		pub        string
		genresJSON string
		players    string
		rating      sql.NullFloat64
		region      string
		releaseType string
		ssID        sql.NullInt64
		igdbID     sql.NullInt64
		sgdbID     sql.NullInt64
		srcPrio    string
		fsJSON     string
		pfJSON     string
	}
	var affected []gameRow
	for rows.Next() {
		var r gameRow
		if err := rows.Scan(
			&r.id, &r.title, &r.altJSON, &r.altText, &r.desc,
			&r.relDate, &r.dev, &r.pub,
			&r.genresJSON, &r.players, &r.rating, &r.region, &r.releaseType,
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
				r.title = strings.TrimSuffix(fallbackName, filepath.Ext(fallbackName))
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

		var ratingVal, ssVal, igdbVal, sgdbVal any
		if r.rating.Valid {
			ratingVal = r.rating.Float64
		}
		if r.ssID.Valid {
			ssVal = r.ssID.Int64
		}
		if r.igdbID.Valid {
			igdbVal = r.igdbID.Int64
		}
		if r.sgdbID.Valid {
			sgdbVal = r.sgdbID.Int64
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE games SET
				canonical_title = ?, sort_title = ?, normalized_title = ?, alt_titles_json = ?, alt_titles_text = ?,
				description = ?, release_date = ?, developer = ?, publisher = ?,
				genres_json = ?, players = ?, rating = ?, region = ?, release_type = ?,
				screenscraper_id = ?, igdb_id = ?, steamgriddb_id = ?,
				source_priority = ?, field_sources_json = ?, provider_fetched_at = ?
			WHERE id = ?
		`, r.title, storage.ComputeSortTitle(r.title), storage.NormalizeTitle(r.title), r.altJSON, r.altText,
			r.desc, nullEmpty(r.relDate), nullEmpty(r.dev), nullEmpty(r.pub),
			r.genresJSON, nullEmpty(r.players), ratingVal, nullEmpty(r.region), r.releaseType,
			ssVal, igdbVal, sgdbVal,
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
	out := make([]string, 0, len(found))
	for p := range found {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func filterExportBySources(ctx context.Context, db *sql.DB, allowed map[string]bool) error {
	// Delete provider_responses, media_assets, rom_hashes, and games outside allowed sources.
	deleteByCol := func(table, col string) error {
		rows, err := db.QueryContext(ctx, fmt.Sprintf(`SELECT DISTINCT %s FROM %s`, col, table))
		if err != nil {
			return err
		}
		var disallow []string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				_ = rows.Close()
				return err
			}
			if !allowed[strings.ToLower(v)] {
				disallow = append(disallow, v)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, v := range disallow {
			if _, err := db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE %s = ?`, table, col), v); err != nil {
				return err
			}
		}
		return nil
	}

	if err := deleteByCol("provider_responses", "provider"); err != nil {
		return err
	}
	if err := deleteByCol("media_assets", "provider"); err != nil {
		return err
	}
	if err := deleteByCol("rom_hashes", "source"); err != nil {
		return err
	}
	return deleteByCol("games", "source_priority")
}

// ImportSnapshot validates and idempotently merges a .tar.zst snapshot into the local store and CAS.
// Rejects zip-slip paths, symlinks/hardlinks, oversized archives, and corrupted blob SHA-256 digests.
func ImportSnapshot(
	ctx context.Context,
	store *storage.Store,
	cas *storage.MediaCAS,
	opts SnapshotImportOptions,
	logger *slog.Logger,
) (*SnapshotImportResult, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if strings.TrimSpace(opts.InputPath) == "" {
		return nil, fmt.Errorf("snapshot input path is required")
	}
	if opts.MaxDBBytes <= 0 {
		opts.MaxDBBytes = 2 << 30 // 2 GiB
	}
	if opts.MaxTotalBytes <= 0 {
		opts.MaxTotalBytes = 10 << 30 // 10 GiB
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 2000
	}

	f, err := os.Open(opts.InputPath)
	if err != nil {
		return nil, fmt.Errorf("open snapshot %q: %w", opts.InputPath, err)
	}
	defer f.Close()

	zr, err := zstd.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("open zstd stream: %w", err)
	}
	defer zr.Close()

	stageDir, err := os.MkdirTemp("", "retrocache-snap-import-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stageDir)

	tr := tar.NewReader(io.LimitReader(zr, opts.MaxTotalBytes+1))
	var (
		manifest       SnapshotManifest
		hasManifest    bool
		stagedDBPath   string
		stagedBlobs    = make(map[string]string) // expectedSHA256 -> temp file path
		totalExtracted int64
	)

	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read snapshot tar entry: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("unsafe non-regular tar entry %q (type %d)", hdr.Name, hdr.Typeflag)
		}
		if err := validateTarEntryPath(hdr.Name); err != nil {
			return nil, err
		}

		totalExtracted += hdr.Size
		if totalExtracted > opts.MaxTotalBytes {
			return nil, fmt.Errorf("snapshot exceeds max decompressed size (%d bytes)", opts.MaxTotalBytes)
		}

		switch {
		case hdr.Name == "manifest.json":
			raw, err := io.ReadAll(io.LimitReader(tr, 1<<20))
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(raw, &manifest); err != nil {
				return nil, fmt.Errorf("parse manifest.json: %w", err)
			}
			if manifest.FormatVersion != SnapshotFormatVersion {
				return nil, fmt.Errorf("unsupported snapshot format_version %d", manifest.FormatVersion)
			}
			hasManifest = true

		case hdr.Name == "retrocache.db":
			if hdr.Size > opts.MaxDBBytes {
				return nil, fmt.Errorf("snapshot database exceeds max size (%d bytes)", opts.MaxDBBytes)
			}
			stagedDBPath = filepath.Join(stageDir, "retrocache.db")
			if err := copyToFileLimited(stagedDBPath, tr, opts.MaxDBBytes); err != nil {
				return nil, fmt.Errorf("extract retrocache.db: %w", err)
			}

		default:
			m := snapshotBlobPathRe.FindStringSubmatch(hdr.Name)
			if len(m) != 4 || m[3][0:2] != m[1] || m[3][2:4] != m[2] {
				return nil, fmt.Errorf("unexpected tar entry %q", hdr.Name)
			}
			sha := m[3]
			tmpBlobPath := filepath.Join(stageDir, "blob-"+sha)
			if err := copyToFileLimited(tmpBlobPath, tr, 512<<20); err != nil {
				return nil, fmt.Errorf("extract blob %s: %w", sha, err)
			}
			stagedBlobs[sha] = tmpBlobPath
		}
	}

	if !hasManifest || stagedDBPath == "" {
		return nil, fmt.Errorf("invalid snapshot: missing manifest.json or retrocache.db")
	}

	result := &SnapshotImportResult{Manifest: manifest}
	if err := mergeSnapshotDB(ctx, store, cas, stagedDBPath, stagedBlobs, opts.BatchSize, result, logger); err != nil {
		return nil, err
	}
	return result, nil
}

func mergeSnapshotDB(
	ctx context.Context,
	store *storage.Store,
	cas *storage.MediaCAS,
	stagedDBPath string,
	stagedBlobs map[string]string,
	batchSize int,
	res *SnapshotImportResult,
	logger *slog.Logger,
) error {
	dsn, err := storage.SQLiteFileDSN(stagedDBPath, "_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	srcDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer srcDB.Close()

	// 1. Verify and import all CAS blobs first so media_assets FKs succeed cleanly.
	blobMeta := map[string]storage.MediaBlob{}
	bRows, err := srcDB.QueryContext(ctx, `
		SELECT sha256, crc32, md5, sha1, media_category, content_type, size_bytes, created_at, last_accessed_at, access_count
		FROM media_blobs
	`)
	if err == nil {
		for bRows.Next() {
			var b storage.MediaBlob
			if err := bRows.Scan(&b.SHA256, &b.CRC32, &b.MD5, &b.SHA1, &b.MediaCategory, &b.ContentType, &b.SizeBytes, &b.CreatedAt, &b.LastAccessedAt, &b.AccessCount); err != nil {
				_ = bRows.Close()
				return err
			}
			blobMeta[b.SHA256] = b
		}
		if err := bRows.Err(); err != nil {
			_ = bRows.Close()
			return err
		}
		_ = bRows.Close()
	}

	importedBlobs := map[string]bool{}
	for sha, tmpPath := range stagedBlobs {
		if cas == nil {
			continue
		}
		bf, err := os.Open(tmpPath)
		if err != nil {
			return err
		}
		err = cas.ImportVerifiedBlob(ctx, sha, blobMeta[sha], bf, 512<<20)
		_ = bf.Close()
		if err != nil {
			return fmt.Errorf("verify/import blob %s: %w", sha, err)
		}
		importedBlobs[sha] = true
		res.BlobsLoaded++
	}

	// 2. Load rom_hashes grouped by source game_id.
	hashesByGame := map[int64][]storage.RomHash{}
	hRows, err := srcDB.QueryContext(ctx, `
		SELECT game_id, COALESCE(crc32,''), COALESCE(md5,''), COALESCE(sha1,''), COALESCE(rom_size,0), COALESCE(rom_filename,''), source
		FROM rom_hashes
	`)
	if err != nil {
		return err
	}
	for hRows.Next() {
		var (
			gid int64
			h   storage.RomHash
		)
		if err := hRows.Scan(&gid, &h.CRC32, &h.MD5, &h.SHA1, &h.RomSize, &h.RomFilename, &h.Source); err != nil {
			_ = hRows.Close()
			return err
		}
		hashesByGame[gid] = append(hashesByGame[gid], h)
	}
	if err := hRows.Err(); err != nil {
		_ = hRows.Close()
		return err
	}
	_ = hRows.Close()

	// 3. Merge games via deterministic UpsertGame (preserving per-field provenance and provider_fetched_at).
	// Check whether the snapshot DB includes the migration-005 release_type column for pre-005 compatibility.
	hasReleaseTypeCol := false
	if colRows, cerr := srcDB.QueryContext(ctx, `PRAGMA table_info(games)`); cerr == nil {
		for colRows.Next() {
			var cid int
			var colName, colType string
			var notNull int
			var dflt sql.NullString
			var pk int
			if scanErr := colRows.Scan(&cid, &colName, &colType, &notNull, &dflt, &pk); scanErr == nil && strings.EqualFold(colName, "release_type") {
				hasReleaseTypeCol = true
			}
		}
		if err := colRows.Err(); err != nil {
			_ = colRows.Close()
			return err
		}
		_ = colRows.Close()
	}

	releaseTypeExpr := `''`
	if hasReleaseTypeCol {
		releaseTypeExpr = `COALESCE(release_type,'')`
	}
	gRows, err := srcDB.QueryContext(ctx, `
		SELECT
			id, system_slug, canonical_title, alt_titles_json, description,
			COALESCE(release_date,''), COALESCE(developer,''), COALESCE(publisher,''),
			genres_json, COALESCE(players,''), rating, COALESCE(region,''), `+releaseTypeExpr+`,
			screenscraper_id, launchbox_id, igdb_id, steamgriddb_id, source_priority,
			COALESCE(field_sources_json,'{}'), COALESCE(provider_fetched_at,'{}'), updated_at
		FROM games
	`)
	if err != nil {
		return err
	}

	oldToNewGameID := map[int64]int64{}
	for gRows.Next() {
		if ctx.Err() != nil {
			_ = gRows.Close()
			return ctx.Err()
		}
		var (
			oldID      int64
			altJSON    string
			genresJSON string
			fsJSON     string
			pfJSON     string
			rating     sql.NullFloat64
			ssID       sql.NullInt64
			lbID       sql.NullInt64
			igdbID     sql.NullInt64
			sgdbID     sql.NullInt64
			in         storage.UpsertGameInput
		)
		if err := gRows.Scan(
			&oldID, &in.SystemSlug, &in.CanonicalTitle, &altJSON, &in.Description,
			&in.ReleaseDate, &in.Developer, &in.Publisher,
			&genresJSON, &in.Players, &rating, &in.Region, &in.ReleaseType,
			&ssID, &lbID, &igdbID, &sgdbID, &in.Source,
			&fsJSON, &pfJSON, &in.FetchedAt,
		); err != nil {
			_ = gRows.Close()
			return err
		}
		if !hasReleaseTypeCol && strings.EqualFold(in.Source, "libretro") {
			in.ReleaseType = storage.InferReleaseTypeFromTitle(in.CanonicalTitle)
		}
		_ = json.Unmarshal([]byte(altJSON), &in.AltTitles)
		_ = json.Unmarshal([]byte(genresJSON), &in.Genres)
		_ = json.Unmarshal([]byte(fsJSON), &in.FieldSources)
		_ = json.Unmarshal([]byte(pfJSON), &in.ProviderFetchedAt)
		if rating.Valid {
			v := rating.Float64
			in.Rating = &v
		}
		if ssID.Valid {
			v := ssID.Int64
			in.ScreenScraperID = &v
		}
		if lbID.Valid {
			v := lbID.Int64
			in.LaunchBoxID = &v
		}
		if igdbID.Valid {
			v := igdbID.Int64
			in.IGDBID = &v
		}
		if sgdbID.Valid {
			v := sgdbID.Int64
			in.SteamGridDBID = &v
		}
		in.RomHashes = hashesByGame[oldID]

		newID, created, err := store.UpsertGameWithStatus(ctx, in)
		if err != nil {
			_ = gRows.Close()
			return fmt.Errorf("merge snapshot game %q: %w", in.CanonicalTitle, err)
		}
		oldToNewGameID[oldID] = newID
		if created {
			res.GamesCreated++
		} else {
			res.GamesMerged++
		}
		res.HashesAdded += len(in.RomHashes)
	}
	if err := gRows.Err(); err != nil {
		_ = gRows.Close()
		return err
	}
	_ = gRows.Close()

	// 4. Link media_assets whose blobs exist in CAS.
	if cas != nil {
		aRows, err := srcDB.QueryContext(ctx, `
			SELECT cache_key, game_id, provider, endpoint, COALESCE(provider_game_id,''), media_type, COALESCE(region,''), COALESCE(blob_sha256,''), status_code, fetched_at, expires_at
			FROM media_assets
		`)
		if err == nil {
			for aRows.Next() {
				var (
					a         storage.MediaAsset
					oldGID    sql.NullInt64
					expiresAt sql.NullInt64
				)
				if err := aRows.Scan(&a.CacheKey, &oldGID, &a.Provider, &a.Endpoint, &a.ProviderGameID, &a.MediaType, &a.Region, &a.BlobSHA256, &a.StatusCode, &a.FetchedAt, &expiresAt); err != nil {
					continue
				}
				if a.BlobSHA256 != "" && !importedBlobs[a.BlobSHA256] {
					continue
				}
				if oldGID.Valid {
					if mapped, ok := oldToNewGameID[oldGID.Int64]; ok {
						gid := mapped
						a.GameID = &gid
					}
				}
				if expiresAt.Valid {
					v := expiresAt.Int64
					a.ExpiresAt = &v
				}
				if err := cas.UpsertMediaAssetLink(ctx, a); err == nil {
					res.AssetsLinked++
				}
			}
			if err := aRows.Err(); err != nil {
				_ = aRows.Close()
				return err
			}
			_ = aRows.Close()
		}
	}

	// 5. Merge provider_responses (re-mapping game_id).
	rRows, err := srcDB.QueryContext(ctx, `
		SELECT cache_key, provider, endpoint, output_format, status_code, content_type, body_zstd, COALESCE(provider_game_id,''), game_id, COALESCE(system_id,''), fetched_at, expires_at, last_hit_at, hit_count
		FROM provider_responses
	`)
	if err == nil {
		dec, derr := zstd.NewReader(nil)
		if derr != nil {
			_ = rRows.Close()
			return fmt.Errorf("init zstd decoder: %w", derr)
		}
		defer dec.Close()
		for rRows.Next() {
			var (
				r         storage.RawResponse
				bodyZstd  []byte
				oldGID    sql.NullInt64
				expiresAt sql.NullInt64
			)
			if err := rRows.Scan(&r.CacheKey, &r.Provider, &r.Endpoint, &r.OutputFormat, &r.StatusCode, &r.ContentType, &bodyZstd, &r.ProviderGameID, &oldGID, &r.SystemID, &r.FetchedAt, &expiresAt, &r.LastHitAt, &r.HitCount); err != nil {
				continue
			}
			decoded, err := dec.DecodeAll(bodyZstd, nil)
			if err != nil {
				logger.Debug("skipped undecodable raw response in snapshot", "key", r.CacheKey, "error", err)
				continue
			}
			r.Body = decoded
			if oldGID.Valid {
				if mapped, ok := oldToNewGameID[oldGID.Int64]; ok {
					gid := mapped
					r.GameID = &gid
				}
			}
			if expiresAt.Valid {
				v := expiresAt.Int64
				r.ExpiresAt = &v
			}
			if err := store.PutRawResponse(ctx, &r); err == nil {
				res.RawLoaded++
			}
		}
		if err := rRows.Err(); err != nil {
			_ = rRows.Close()
			return err
		}
		_ = rRows.Close()
	}

	// 6. Deduplicate any pre-existing libretro-only regional stubs against newly merged alt titles
	// strictly AFTER media_assets and provider_responses have finished remapping oldToNewGameID.
	if _, err := store.DeduplicateLibretroOrphansByAltTitles(ctx); err != nil {
		return fmt.Errorf("deduplicate libretro alt-title orphans after snapshot import: %w", err)
	}

	_ = batchSize
	return nil
}

func validateTarEntryPath(name string) error {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return fmt.Errorf("unsafe tar entry path %q", name)
	}
	cleaned := filepath.ToSlash(filepath.Clean(name))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") || cleaned != name {
		return fmt.Errorf("path traversal detected in tar entry %q", name)
	}
	return nil
}

func copyToFileLimited(dstPath string, r io.Reader, maxBytes int64) error {
	out, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	written, err := io.Copy(out, io.LimitReader(r, maxBytes+1))
	closeErr := out.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if written > maxBytes {
		_ = os.Remove(dstPath)
		return fmt.Errorf("tar entry exceeds max allowed size (%d bytes)", maxBytes)
	}
	return nil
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
