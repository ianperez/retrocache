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
	"strings"

	"github.com/ianperez/retrocache/internal/storage"
	"github.com/klauspost/compress/zstd"
)

var snapshotBlobPathRe = regexp.MustCompile(`^blobs/([0-9a-f]{2})/([0-9a-f]{2})/([0-9a-f]{64})$`)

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
		if !isSafeTarPath(hdr.Name) {
			return nil, fmt.Errorf("unsafe tar entry path %q", hdr.Name)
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
			if _, err := copyToFileLimited(stagedDBPath, tr, opts.MaxDBBytes); err != nil {
				return nil, fmt.Errorf("extract retrocache.db: %w", err)
			}

		default:
			m := snapshotBlobPathRe.FindStringSubmatch(hdr.Name)
			if len(m) != 4 || m[3][0:2] != m[1] || m[3][2:4] != m[2] {
				return nil, fmt.Errorf("unexpected tar entry %q", hdr.Name)
			}
			sha := m[3]
			tmpBlobPath := filepath.Join(stageDir, "blob-"+sha)
			if _, err := copyToFileLimited(tmpBlobPath, tr, 512<<20); err != nil {
				return nil, fmt.Errorf("extract blob %s: %w", sha, err)
			}
			stagedBlobs[sha] = tmpBlobPath
		}
	}

	if !hasManifest || stagedDBPath == "" {
		return nil, fmt.Errorf("invalid snapshot: missing manifest.json or retrocache.db")
	}

	result := &SnapshotImportResult{Manifest: manifest}
	if err := mergeSnapshotDB(ctx, store, cas, stagedDBPath, stagedBlobs, result, logger); err != nil {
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
	importedBlobs, err := importSnapshotBlobs(ctx, srcDB, cas, stagedBlobs, res)
	if err != nil {
		return err
	}

	// 2. Load rom_hashes grouped by source game_id.
	hashesByGame, err := loadSnapshotRomHashes(ctx, srcDB)
	if err != nil {
		return err
	}

	// 3. Merge games via deterministic UpsertGameWithStatus (preserving provenance and provider_fetched_at).
	oldToNewGameID, err := mergeSnapshotGames(ctx, srcDB, store, hashesByGame, res)
	if err != nil {
		return err
	}

	// 4. Link media_assets whose blobs exist in CAS.
	if cas != nil {
		if err := linkSnapshotMediaAssets(ctx, srcDB, cas, importedBlobs, oldToNewGameID, res); err != nil {
			return err
		}
	}

	// 5. Merge provider_responses (re-mapping game_id).
	if err := mergeSnapshotRawResponses(ctx, srcDB, store, oldToNewGameID, res, logger); err != nil {
		return err
	}

	// 6. Deduplicate any pre-existing libretro-only regional stubs against newly merged alt titles
	// strictly AFTER media_assets and provider_responses have finished remapping oldToNewGameID.
	if _, err := store.DeduplicateLibretroOrphansByAltTitles(ctx); err != nil {
		return fmt.Errorf("deduplicate libretro alt-title orphans after snapshot import: %w", err)
	}
	return nil
}

func importSnapshotBlobs(
	ctx context.Context,
	srcDB *sql.DB,
	cas *storage.MediaCAS,
	stagedBlobs map[string]string,
	res *SnapshotImportResult,
) (map[string]bool, error) {
	blobMeta := map[string]storage.MediaBlob{}
	if bRows, err := srcDB.QueryContext(ctx, `
		SELECT sha256, crc32, md5, sha1, media_category, content_type, size_bytes, created_at, last_accessed_at, access_count
		FROM media_blobs
	`); err == nil {
		for bRows.Next() {
			var b storage.MediaBlob
			if err := bRows.Scan(&b.SHA256, &b.CRC32, &b.MD5, &b.SHA1, &b.MediaCategory, &b.ContentType, &b.SizeBytes, &b.CreatedAt, &b.LastAccessedAt, &b.AccessCount); err != nil {
				_ = bRows.Close()
				return nil, err
			}
			blobMeta[b.SHA256] = b
		}
		if err := bRows.Err(); err != nil {
			_ = bRows.Close()
			return nil, err
		}
		_ = bRows.Close()
	}

	importedBlobs := map[string]bool{}
	if cas == nil {
		return importedBlobs, nil
	}
	for sha, tmpPath := range stagedBlobs {
		bf, err := os.Open(tmpPath)
		if err != nil {
			return nil, err
		}
		err = cas.ImportVerifiedBlob(ctx, sha, blobMeta[sha], bf, 512<<20)
		_ = bf.Close()
		if err != nil {
			return nil, fmt.Errorf("verify/import blob %s: %w", sha, err)
		}
		importedBlobs[sha] = true
		res.BlobsLoaded++
	}
	return importedBlobs, nil
}

func loadSnapshotRomHashes(ctx context.Context, srcDB *sql.DB) (map[int64][]storage.RomHash, error) {
	hashesByGame := map[int64][]storage.RomHash{}
	hRows, err := srcDB.QueryContext(ctx, `
		SELECT game_id, COALESCE(crc32,''), COALESCE(md5,''), COALESCE(sha1,''), COALESCE(rom_size,0), COALESCE(rom_filename,''), source
		FROM rom_hashes
	`)
	if err != nil {
		return nil, err
	}
	defer hRows.Close()

	for hRows.Next() {
		var (
			gid int64
			h   storage.RomHash
		)
		if err := hRows.Scan(&gid, &h.CRC32, &h.MD5, &h.SHA1, &h.RomSize, &h.RomFilename, &h.Source); err != nil {
			return nil, err
		}
		hashesByGame[gid] = append(hashesByGame[gid], h)
	}
	return hashesByGame, hRows.Err()
}

func mergeSnapshotGames(
	ctx context.Context,
	srcDB *sql.DB,
	store *storage.Store,
	hashesByGame map[int64][]storage.RomHash,
	res *SnapshotImportResult,
) (map[int64]int64, error) {
	// Check whether the snapshot DB includes migration-005 release_type and migration-009
	// age_ratings_json columns for backwards compatibility with older snapshots.
	hasReleaseTypeCol := false
	hasAgeRatingsCol := false
	if colRows, cerr := srcDB.QueryContext(ctx, `PRAGMA table_info(games)`); cerr == nil {
		for colRows.Next() {
			var (
				cid, notNull, pk int
				colName, colType string
				dflt             sql.NullString
			)
			if scanErr := colRows.Scan(&cid, &colName, &colType, &notNull, &dflt, &pk); scanErr == nil {
				switch strings.ToLower(colName) {
				case "release_type":
					hasReleaseTypeCol = true
				case "age_ratings_json":
					hasAgeRatingsCol = true
				}
			}
		}
		if err := colRows.Err(); err != nil {
			_ = colRows.Close()
			return nil, err
		}
		_ = colRows.Close()
	}

	releaseTypeExpr := `''`
	if hasReleaseTypeCol {
		releaseTypeExpr = `COALESCE(release_type,'')`
	}
	ageRatingsExpr := `'[]'`
	if hasAgeRatingsCol {
		ageRatingsExpr = `COALESCE(age_ratings_json,'[]')`
	}
	gRows, err := srcDB.QueryContext(ctx, `
		SELECT
			id, system_slug, canonical_title, alt_titles_json, description,
			COALESCE(release_date,''), COALESCE(developer,''), COALESCE(publisher,''),
			genres_json, COALESCE(players,''), rating, COALESCE(region,''), `+releaseTypeExpr+`,
			`+ageRatingsExpr+`,
			screenscraper_id, launchbox_id, igdb_id, steamgriddb_id, source_priority,
			COALESCE(field_sources_json,'{}'), COALESCE(provider_fetched_at,'{}'), updated_at
		FROM games
	`)
	if err != nil {
		return nil, err
	}
	defer gRows.Close()

	oldToNewGameID := map[int64]int64{}
	for gRows.Next() {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var (
			oldID                                           int64
			altJSON, genresJSON, ageRatingsJSON, fsJSON, pf string
			rating                                          sql.NullFloat64
			ssID, lbID, igdbID, sgdbID                      sql.NullInt64
			in                                              storage.UpsertGameInput
		)
		if err := gRows.Scan(
			&oldID, &in.SystemSlug, &in.CanonicalTitle, &altJSON, &in.Description,
			&in.ReleaseDate, &in.Developer, &in.Publisher,
			&genresJSON, &in.Players, &rating, &in.Region, &in.ReleaseType,
			&ageRatingsJSON,
			&ssID, &lbID, &igdbID, &sgdbID, &in.Source,
			&fsJSON, &pf, &in.FetchedAt,
		); err != nil {
			return nil, err
		}
		if !hasReleaseTypeCol && strings.EqualFold(in.Source, "libretro") {
			in.ReleaseType = storage.InferReleaseTypeFromTitle(in.CanonicalTitle)
		}
		_ = json.Unmarshal([]byte(altJSON), &in.AltTitles)
		_ = json.Unmarshal([]byte(genresJSON), &in.Genres)
		_ = json.Unmarshal([]byte(ageRatingsJSON), &in.AgeRatings)
		_ = json.Unmarshal([]byte(fsJSON), &in.FieldSources)
		_ = json.Unmarshal([]byte(pf), &in.ProviderFetchedAt)
		in.Rating = nullFloat64Ptr(rating)
		in.ScreenScraperID = nullInt64Ptr(ssID)
		in.LaunchBoxID = nullInt64Ptr(lbID)
		in.IGDBID = nullInt64Ptr(igdbID)
		in.SteamGridDBID = nullInt64Ptr(sgdbID)
		in.RomHashes = hashesByGame[oldID]

		newID, created, err := store.UpsertGameWithStatus(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("merge snapshot game %q: %w", in.CanonicalTitle, err)
		}
		oldToNewGameID[oldID] = newID
		if created {
			res.GamesCreated++
		} else {
			res.GamesMerged++
		}
		res.HashesAdded += len(in.RomHashes)
	}
	return oldToNewGameID, gRows.Err()
}

func linkSnapshotMediaAssets(
	ctx context.Context,
	srcDB *sql.DB,
	cas *storage.MediaCAS,
	importedBlobs map[string]bool,
	oldToNewGameID map[int64]int64,
	res *SnapshotImportResult,
) error {
	aRows, err := srcDB.QueryContext(ctx, `
		SELECT cache_key, game_id, provider, endpoint, COALESCE(provider_game_id,''), media_type, COALESCE(region,''), COALESCE(blob_sha256,''), status_code, fetched_at, expires_at
		FROM media_assets
	`)
	if err != nil {
		return nil
	}
	defer aRows.Close()

	for aRows.Next() {
		var (
			a                 storage.MediaAsset
			oldGID, expiresAt sql.NullInt64
		)
		if err := aRows.Scan(&a.CacheKey, &oldGID, &a.Provider, &a.Endpoint, &a.ProviderGameID, &a.MediaType, &a.Region, &a.BlobSHA256, &a.StatusCode, &a.FetchedAt, &expiresAt); err != nil {
			continue
		}
		if a.BlobSHA256 != "" && !importedBlobs[a.BlobSHA256] {
			continue
		}
		a.GameID = remapGameID(oldGID, oldToNewGameID)
		a.ExpiresAt = nullInt64Ptr(expiresAt)
		if err := cas.UpsertMediaAssetLink(ctx, a); err == nil {
			res.AssetsLinked++
		}
	}
	return aRows.Err()
}

func mergeSnapshotRawResponses(
	ctx context.Context,
	srcDB *sql.DB,
	store *storage.Store,
	oldToNewGameID map[int64]int64,
	res *SnapshotImportResult,
	logger *slog.Logger,
) error {
	rRows, err := srcDB.QueryContext(ctx, `
		SELECT cache_key, provider, endpoint, output_format, status_code, content_type, body_zstd, COALESCE(provider_game_id,''), game_id, COALESCE(system_id,''), fetched_at, expires_at, last_hit_at, hit_count
		FROM provider_responses
	`)
	if err != nil {
		return nil
	}
	defer rRows.Close()

	dec, err := zstd.NewReader(nil)
	if err != nil {
		return fmt.Errorf("init zstd decoder: %w", err)
	}
	defer dec.Close()

	for rRows.Next() {
		var (
			r                 storage.RawResponse
			bodyZstd          []byte
			oldGID, expiresAt sql.NullInt64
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
		r.GameID = remapGameID(oldGID, oldToNewGameID)
		r.ExpiresAt = nullInt64Ptr(expiresAt)
		if err := store.PutRawResponse(ctx, &r); err == nil {
			res.RawLoaded++
		}
	}
	return rRows.Err()
}

func nullInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

func nullFloat64Ptr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

func remapGameID(oldGID sql.NullInt64, mapping map[int64]int64) *int64 {
	if !oldGID.Valid {
		return nil
	}
	if mapped, ok := mapping[oldGID.Int64]; ok {
		gid := mapped
		return &gid
	}
	return nil
}
