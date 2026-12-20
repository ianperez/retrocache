package storage

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// BulkUpsertResult summarizes a batched canonical upsert operation.
type BulkUpsertResult struct {
	Inserted    int
	Merged      int
	Skipped     int
	HashesAdded int
}

// UpsertGamesBatch deterministically matches and merges a batch of canonical game records
// inside a single SQLite write transaction. Reuses the exact matching and provenance merge
// rules of UpsertGame (never using INSERT OR REPLACE).
func (s *Store) UpsertGamesBatch(ctx context.Context, inputs []UpsertGameInput) (BulkUpsertResult, error) {
	var res BulkUpsertResult
	if len(inputs) == 0 {
		return res, nil
	}

	now := time.Now().UTC().Unix()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()

	ensuredSystems := make(map[string]string, 16)

	for _, in := range inputs {
		if ctx.Err() != nil {
			return BulkUpsertResult{}, ctx.Err()
		}
		if strings.TrimSpace(in.CanonicalTitle) == "" {
			res.Skipped++
			continue
		}
		if in.FetchedAt == 0 {
			in.FetchedAt = now
		}
		if in.Source == "" {
			in.Source = "unknown"
		}

		sysKey := fmt.Sprintf("%s|%d", strings.ToLower(strings.TrimSpace(in.SystemSlug)), in.ScreenScraperSysID)
		slug, ok := ensuredSystems[sysKey]
		if !ok {
			slug, err = EnsureSystemTx(ctx, tx, in.SystemSlug, in.SystemDisplayName, in.ScreenScraperSysID)
			if err != nil {
				return BulkUpsertResult{}, fmt.Errorf("ensure system %q: %w", in.SystemSlug, err)
			}
			ensuredSystems[sysKey] = slug
		}
		in.SystemSlug = slug

		normTitle := NormalizeTitle(in.CanonicalTitle)
		existing, err := findExistingGameTx(ctx, tx, in, normTitle)
		if err != nil {
			return BulkUpsertResult{}, err
		}

		var gameID int64
		targetSlug := in.SystemSlug
		if existing == nil {
			gameID, err = insertGameTx(ctx, tx, in, normTitle, now)
			if err != nil {
				return BulkUpsertResult{}, err
			}
			res.Inserted++
		} else {
			gameID = existing.ID
			targetSlug = existing.SystemSlug
			if !in.PreserveExistingFields {
				if err := mergeAndUpdateGameTx(ctx, tx, existing, in, normTitle, now); err != nil {
					return BulkUpsertResult{}, err
				}
			}
			res.Merged++
		}

		if len(in.RomHashes) > 0 {
			added, err := insertRomHashesTx(ctx, tx, gameID, targetSlug, in.Source, in.RomHashes)
			if err != nil {
				return BulkUpsertResult{}, err
			}
			res.HashesAdded += added
		}
	}

	if err := tx.Commit(); err != nil {
		return BulkUpsertResult{}, err
	}
	return res, nil
}

// AppendAltTitlesByLaunchBoxID attaches LaunchBox <GameAlternateName> entries to matching
// canonical games in a single write transaction, automatically updating FTS5 via triggers.
func (s *Store) AppendAltTitlesByLaunchBoxID(ctx context.Context, alts map[int64][]string) (int, error) {
	if len(alts) == 0 {
		return 0, nil
	}

	now := time.Now().UTC().Unix()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	updated := 0
	matchedIDs := make(map[int64]struct{}, len(alts))
	for lbID, newNames := range alts {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if lbID <= 0 || len(newNames) == 0 {
			continue
		}
		g, err := getGameWhereTx(ctx, tx, `WHERE launchbox_id = ?`, lbID)
		if err != nil {
			return 0, err
		}
		if g == nil {
			continue
		}
		matchedIDs[g.ID] = struct{}{}
		merged := dedupeStrings(append(g.AltTitles, newNames...))
		if len(merged) == len(g.AltTitles) {
			if err := syncGameAltTitlesTx(ctx, tx, g.ID, g.SystemSlug, merged); err != nil {
				return 0, err
			}
			continue
		}
		altJSON, _ := json.Marshal(merged)
		altText := strings.Join(merged, "\n")
		if g.FieldSources == nil {
			g.FieldSources = map[string]string{}
		}
		if g.FieldSources["alt_titles"] == "" {
			g.FieldSources["alt_titles"] = "launchbox"
		}
		fsJSON, _ := json.Marshal(g.FieldSources)
		if _, err := tx.ExecContext(ctx, `
			UPDATE games SET alt_titles_json = ?, alt_titles_text = ?, field_sources_json = ?, updated_at = ? WHERE id = ?
		`, string(altJSON), altText, string(fsJSON), now, g.ID); err != nil {
			return 0, err
		}
		if err := syncGameAltTitlesTx(ctx, tx, g.ID, g.SystemSlug, merged); err != nil {
			return 0, err
		}
		updated++
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}

	if len(matchedIDs) > 0 {
		if _, err := deduplicateLibretroOrphansByAltTitles(ctx, s.writeDB, matchedIDs); err != nil {
			return updated, fmt.Errorf("deduplicate libretro alt-title orphans: %w", err)
		}
	}
	return updated, nil
}

// ListGamesNeedingScreenScraper returns canonical games that have not yet been enriched
// by ScreenScraper (for background trickle pre-warming).
func (s *Store) ListGamesNeedingScreenScraper(ctx context.Context, systemSlug string, limit int) ([]Game, error) {
	return s.ListGamesMissingProvider(ctx, "screenscraper", systemSlug, limit)
}

// ListGamesMissingProvider returns canonical games not yet fetched from the given allowlisted provider.
// For "hasheous", restricts results to games having at least one ROM hash (crc32/md5/sha1) so
// hashless metadata-only entries do not starve the batch limit.
func (s *Store) ListGamesMissingProvider(ctx context.Context, provider, systemSlug string, limit int) ([]Game, error) {
	prov := strings.ToLower(strings.TrimSpace(provider))
	switch prov {
	case "screenscraper", "hasheous", "igdb", "steamgriddb":
	default:
		return nil, fmt.Errorf("unsupported provider %q", provider)
	}
	if limit <= 0 {
		limit = 500
	}
	sys := strings.ToLower(strings.TrimSpace(systemSlug))
	likePattern := `%"` + prov + `"%`

	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT`)
	sb.WriteString(gameSelectColumnsAliased)
	sb.WriteString(`
		FROM games g
		WHERE g.provider_fetched_at NOT LIKE ?
	`)
	args = append(args, likePattern)
	if sys != "" {
		sb.WriteString(` AND g.system_slug = ?`)
		args = append(args, sys)
	}
	if prov == "hasheous" {
		sb.WriteString(` AND EXISTS (
			SELECT 1 FROM rom_hashes rh
			WHERE rh.game_id = g.id
			  AND (NULLIF(rh.sha1,'') IS NOT NULL OR NULLIF(rh.md5,'') IS NOT NULL OR NULLIF(rh.crc32,'') IS NOT NULL)
		)`)
	}
	sb.WriteString(` ORDER BY g.id ASC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.readDB.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Game
	for rows.Next() {
		g, err := scanGameRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *g)
	}
	return out, rows.Err()
}

// CommitMediaFromFile ingests a local media file (e.g. from ES-DE or Skyscraper) into the
// extensionless SHA-256 CAS store and links it to media_assets.
func (c *MediaCAS) CommitMediaFromFile(
	ctx context.Context,
	filePath string,
	maxFileBytes int64,
	categoryHint string,
	asset MetaCommitInfo,
) (*MediaAsset, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(filePath)))
	return c.CommitMediaFromReader(ctx, f, ct, maxFileBytes, categoryHint, asset)
}

// ImportVerifiedBlob writes a blob stream from a portable snapshot into <media_dir>/tmp/,
// verifies that its actual SHA-256 matches expectedSHA256, commits it atomically into CAS
// under the bucket Lock, and upserts its metadata into media_blobs.
func (c *MediaCAS) ImportVerifiedBlob(
	ctx context.Context,
	expectedSHA256 string,
	meta MediaBlob,
	r io.Reader,
	maxBytes int64,
) error {
	if !validSHA256Re.MatchString(expectedSHA256) {
		return fmt.Errorf("invalid snapshot blob sha256 %q", expectedSHA256)
	}

	tmpFile, err := os.CreateTemp(c.tmpDir, "snap-*.tmp")
	if err != nil {
		return fmt.Errorf("create snapshot blob temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		_ = tmpFile.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	sha256H := sha256.New()
	crc32H := crc32.NewIEEE()
	md5H := md5.New()
	sha1H := sha1.New()
	mw := io.MultiWriter(tmpFile, sha256H, crc32H, md5H, sha1H)

	src := r
	if maxBytes > 0 {
		src = io.LimitReader(r, maxBytes+1)
	}
	written, err := io.Copy(mw, src)
	if err != nil {
		return err
	}
	if maxBytes > 0 && written > maxBytes {
		return ErrMediaTooLarge
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}

	actualSHA256 := hex.EncodeToString(sha256H.Sum(nil))
	if actualSHA256 != expectedSHA256 {
		return fmt.Errorf("snapshot blob checksum mismatch: expected %s, got %s", expectedSHA256, actualSHA256)
	}

	dstPath, err := c.BlobPath(actualSHA256)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}

	now := time.Now().UTC().Unix()
	if meta.CreatedAt == 0 {
		meta.CreatedAt = now
	}
	if meta.LastAccessedAt == 0 {
		meta.LastAccessedAt = now
	}
	if meta.MediaCategory == "" {
		meta.MediaCategory = "image"
	}
	if meta.ContentType == "" {
		meta.ContentType = "application/octet-stream"
	}
	crcHex := fmt.Sprintf("%08X", crc32H.Sum32())
	md5Hex := hex.EncodeToString(md5H.Sum(nil))
	sha1Hex := hex.EncodeToString(sha1H.Sum(nil))

	lock := c.bucketFor(actualSHA256)
	lock.Lock()
	defer lock.Unlock()

	if err := os.Rename(tmpPath, dstPath); err != nil {
		return fmt.Errorf("commit snapshot blob into cas: %w", err)
	}
	cleanup = false

	_, err = c.store.writeDB.ExecContext(ctx, `
		INSERT INTO media_blobs (
			sha256, crc32, md5, sha1, media_category, content_type,
			size_bytes, created_at, last_accessed_at, access_count
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(sha256) DO UPDATE SET
			last_accessed_at = MAX(media_blobs.last_accessed_at, excluded.last_accessed_at)
	`, actualSHA256, crcHex, md5Hex, sha1Hex, meta.MediaCategory, meta.ContentType, written, meta.CreatedAt, meta.LastAccessedAt)
	return err
}

// UpsertMediaAssetLink idempotently links a media_assets entry (used during snapshot import).
func (c *MediaCAS) UpsertMediaAssetLink(ctx context.Context, asset MediaAsset) error {
	now := time.Now().UTC().Unix()
	if asset.FetchedAt == 0 {
		asset.FetchedAt = now
	}
	_, err := c.store.writeDB.ExecContext(ctx, `
		INSERT INTO media_assets (
			cache_key, game_id, provider, endpoint, provider_game_id,
			media_type, region, blob_sha256, status_code, fetched_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(cache_key) DO UPDATE SET
			game_id = COALESCE(media_assets.game_id, excluded.game_id),
			blob_sha256 = COALESCE(media_assets.blob_sha256, excluded.blob_sha256),
			status_code = CASE WHEN media_assets.status_code = 200 THEN 200 ELSE excluded.status_code END
	`, asset.CacheKey, asset.GameID, asset.Provider, asset.Endpoint, nullStr(asset.ProviderGameID),
		asset.MediaType, nullStr(asset.Region), nullStr(asset.BlobSHA256), asset.StatusCode, asset.FetchedAt, asset.ExpiresAt)
	return err
}
