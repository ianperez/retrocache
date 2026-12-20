package storage

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ianperez/retrocache/internal/config"
)

var (
	// ErrMediaTooLarge indicates an upstream media body exceeded max_file_bytes.
	ErrMediaTooLarge = errors.New("media file exceeds max_file_bytes")
	// ErrMediaInvalidBody indicates the sniffed payload is an error page / NOMEDIA text instead of valid media.
	ErrMediaInvalidBody = errors.New("invalid or error media body")
	// ErrMediaNotFoundBody indicates ScreenScraper returned a NOMEDIA sentinel body on HTTP 200.
	ErrMediaNotFoundBody = errors.New("upstream returned NOMEDIA")
	// ErrBlobMissing indicates the CAS file was absent on disk (self-healed).
	ErrBlobMissing = errors.New("media blob missing on disk")

	validSHA256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// MediaBlob describes a deduplicated content-addressed blob stored on disk.
type MediaBlob struct {
	SHA256         string `json:"sha256"`
	CRC32          string `json:"crc32"`
	MD5            string `json:"md5"`
	SHA1           string `json:"sha1"`
	MediaCategory  string `json:"media_category"`
	ContentType    string `json:"content_type"`
	SizeBytes      int64  `json:"size_bytes"`
	CreatedAt      int64  `json:"created_at"`
	LastAccessedAt int64  `json:"last_accessed_at"`
	AccessCount    int64  `json:"access_count"`
}

// MediaAsset maps a logical provider/game media query to a CAS blob (or a negative-cached 404).
type MediaAsset struct {
	CacheKey       string     `json:"cache_key"`
	GameID         *int64     `json:"game_id,omitempty"`
	Provider       string     `json:"provider"`
	Endpoint       string     `json:"endpoint"`
	ProviderGameID string     `json:"provider_game_id,omitempty"`
	MediaType      string     `json:"media_type"`
	Region         string     `json:"region,omitempty"`
	BlobSHA256     string     `json:"blob_sha256,omitempty"`
	StatusCode     int        `json:"status_code"`
	FetchedAt      int64      `json:"fetched_at"`
	ExpiresAt      *int64     `json:"expires_at,omitempty"`
	Blob           *MediaBlob `json:"blob,omitempty"`
}

// IsExpired reports whether a negative-cached media asset has expired.
func (a *MediaAsset) IsExpired(now time.Time) bool {
	return a.ExpiresAt != nil && *a.ExpiresAt <= now.UTC().Unix()
}

// MediaCAS manages extensionless SHA-256 blobs with 256-bucket striped RWMutex locking.
// Strict lock-order invariant: ALWAYS acquire bucketLock BEFORE writeDB transactions (never reverse).
type MediaCAS struct {
	store    *Store
	mediaDir string
	blobsDir string
	tmpDir   string
	logger   *slog.Logger
	buckets  [256]sync.RWMutex
}

// NewMediaCAS creates the required blobs/ and tmp/ directories under mediaDir.
func NewMediaCAS(store *Store, mediaDir string, logger *slog.Logger) (*MediaCAS, error) {
	if logger == nil {
		logger = slog.Default()
	}
	blobsDir := filepath.Join(mediaDir, "blobs")
	tmpDir := filepath.Join(mediaDir, "tmp")
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		return nil, fmt.Errorf("create blobs dir: %w", err)
	}
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, fmt.Errorf("create tmp dir: %w", err)
	}
	return &MediaCAS{
		store:    store,
		mediaDir: mediaDir,
		blobsDir: blobsDir,
		tmpDir:   tmpDir,
		logger:   logger,
	}, nil
}

func (c *MediaCAS) bucketFor(sha256Hex string) *sync.RWMutex {
	if len(sha256Hex) < 2 {
		return &c.buckets[0]
	}
	b, err := hex.DecodeString(sha256Hex[:2])
	if err != nil || len(b) == 0 {
		return &c.buckets[0]
	}
	return &c.buckets[b[0]]
}

// BlobPath returns the extensionless disk path for a validated SHA-256 hex digest.
func (c *MediaCAS) BlobPath(sha256Hex string) (string, error) {
	if !validSHA256Re.MatchString(sha256Hex) {
		return "", fmt.Errorf("invalid sha256 digest %q", sha256Hex)
	}
	return filepath.Join(c.blobsDir, sha256Hex[0:2], sha256Hex[2:4], sha256Hex), nil
}

// StartupCleanup removes leftover tmp/ files and orphan blobs on disk absent from media_blobs.
func (c *MediaCAS) StartupCleanup(ctx context.Context) error {
	entries, err := os.ReadDir(c.tmpDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read media tmp dir %q: %w", c.tmpDir, err)
		}
	} else {
		for _, e := range entries {
			if err := os.RemoveAll(filepath.Join(c.tmpDir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				c.logger.Warn("failed to remove leftover media temp entry", "name", e.Name(), "error", err)
			}
		}
	}
	return c.GCOrphanBlobs(ctx)
}

// GCOrphanBlobs deletes on-disk blob files not present in SQLite media_blobs.
func (c *MediaCAS) GCOrphanBlobs(ctx context.Context) error {
	known := make(map[string]struct{})
	rows, err := c.store.readDB.QueryContext(ctx, `SELECT sha256 FROM media_blobs`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan media_blobs sha256: %w", err)
		}
		known[sha] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate media_blobs sha256: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close media_blobs rows: %w", err)
	}

	return filepath.WalkDir(c.blobsDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := d.Name()
		if !validSHA256Re.MatchString(name) {
			_ = os.Remove(path)
			return nil
		}
		if _, ok := known[name]; ok {
			return nil
		}
		lock := c.bucketFor(name)
		lock.Lock()
		// Re-check inside lock before deleting.
		var exists int
		err := c.store.readDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM media_blobs WHERE sha256 = ?`, name).Scan(&exists)
		if err == nil && exists == 0 {
			_ = os.Remove(path)
		}
		lock.Unlock()
		return nil
	})
}

// LookupMediaAsset looks up a media_assets entry (including joined media_blobs metadata when present).
func (c *MediaCAS) LookupMediaAsset(ctx context.Context, cacheKey string) (*MediaAsset, error) {
	row := c.store.readDB.QueryRowContext(ctx, `
		SELECT
			a.cache_key, a.game_id, a.provider, a.endpoint, COALESCE(a.provider_game_id, ''),
			a.media_type, COALESCE(a.region, ''), COALESCE(a.blob_sha256, ''),
			a.status_code, a.fetched_at, a.expires_at,
			COALESCE(b.crc32, ''), COALESCE(b.md5, ''), COALESCE(b.sha1, ''),
			COALESCE(b.media_category, ''), COALESCE(b.content_type, ''),
			COALESCE(b.size_bytes, 0), COALESCE(b.created_at, 0),
			COALESCE(b.last_accessed_at, 0), COALESCE(b.access_count, 0)
		FROM media_assets a
		LEFT JOIN media_blobs b ON b.sha256 = a.blob_sha256
		WHERE a.cache_key = ?
	`, cacheKey)
	return scanMediaAssetRow(row)
}

// ListGameMedia returns all available cached media assets (status_code = 200 and non-null blob) for a canonical game.
func (c *MediaCAS) ListGameMedia(ctx context.Context, gameID int64) ([]MediaAsset, error) {
	rows, err := c.store.readDB.QueryContext(ctx, `
		SELECT
			a.cache_key, a.game_id, a.provider, a.endpoint, COALESCE(a.provider_game_id, ''),
			a.media_type, COALESCE(a.region, ''), a.blob_sha256,
			a.status_code, a.fetched_at, a.expires_at,
			b.crc32, b.md5, b.sha1, b.media_category, b.content_type,
			b.size_bytes, b.created_at, b.last_accessed_at, b.access_count
		FROM media_assets a
		JOIN media_blobs b ON b.sha256 = a.blob_sha256
		WHERE a.game_id = ? AND a.status_code = 200 AND a.blob_sha256 IS NOT NULL
		ORDER BY a.media_type ASC, a.region ASC
	`, gameID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []MediaAsset
	for rows.Next() {
		a, err := scanMediaAssetRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// ListGameMediaBatch returns all available cached media assets (status_code = 200 and non-null blob)
// for the given canonical game IDs in a single SQL query keyed by game_id.
func (c *MediaCAS) ListGameMediaBatch(ctx context.Context, gameIDs []int64) (map[int64][]MediaAsset, error) {
	out := make(map[int64][]MediaAsset, len(gameIDs))
	if len(gameIDs) == 0 {
		return out, nil
	}
	seen := make(map[int64]struct{}, len(gameIDs))
	placeholders := make([]string, 0, len(gameIDs))
	args := make([]any, 0, len(gameIDs))
	for _, id := range gameIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	if len(args) == 0 {
		return out, nil
	}

	query := `
		SELECT
			a.cache_key, a.game_id, a.provider, a.endpoint, COALESCE(a.provider_game_id, ''),
			a.media_type, COALESCE(a.region, ''), a.blob_sha256,
			a.status_code, a.fetched_at, a.expires_at,
			b.crc32, b.md5, b.sha1, b.media_category, b.content_type,
			b.size_bytes, b.created_at, b.last_accessed_at, b.access_count
		FROM media_assets a
		JOIN media_blobs b ON b.sha256 = a.blob_sha256
		WHERE a.game_id IN (` + strings.Join(placeholders, ",") + `)
		  AND a.status_code = 200 AND a.blob_sha256 IS NOT NULL
		ORDER BY a.game_id ASC, a.media_type ASC, a.region ASC
	`
	rows, err := c.store.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		a, err := scanMediaAssetRows(rows)
		if err != nil {
			return nil, err
		}
		if a.GameID != nil {
			out[*a.GameID] = append(out[*a.GameID], *a)
		}
	}
	return out, rows.Err()
}

// FindGameMediaByType selects the best cached media asset for (gameID, mediaType) honoring preferredRegions.
func (c *MediaCAS) FindGameMediaByType(ctx context.Context, gameID int64, mediaType string, preferredRegions []string) (*MediaAsset, error) {
	all, err := c.ListGameMedia(ctx, gameID)
	if err != nil {
		return nil, err
	}
	var candidates []MediaAsset
	for _, a := range all {
		if strings.EqualFold(a.MediaType, mediaType) {
			candidates = append(candidates, a)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	// Deterministic provider-priority ordering before region matching.
	sort.Slice(candidates, func(i, j int) bool {
		ri, rj := sourceRank(candidates[i].Provider), sourceRank(candidates[j].Provider)
		if ri != rj {
			return ri > rj
		}
		if candidates[i].FetchedAt != candidates[j].FetchedAt {
			return candidates[i].FetchedAt > candidates[j].FetchedAt
		}
		return candidates[i].CacheKey < candidates[j].CacheKey
	})
	if len(preferredRegions) > 0 {
		for _, pref := range preferredRegions {
			for i := range candidates {
				if strings.EqualFold(candidates[i].Region, pref) {
					return &candidates[i], nil
				}
			}
		}
	}
	return &candidates[0], nil
}

// PutNegativeMediaAsset caches a 404 / NOMEDIA response with an expiry TTL.
func (c *MediaCAS) PutNegativeMediaAsset(ctx context.Context, asset MediaAsset) error {
	now := time.Now().UTC().Unix()
	if asset.FetchedAt == 0 {
		asset.FetchedAt = now
	}
	asset.StatusCode = http.StatusNotFound

	_, err := c.store.writeDB.ExecContext(ctx, `
		INSERT INTO media_assets (
			cache_key, game_id, provider, endpoint, provider_game_id,
			media_type, region, blob_sha256, status_code, fetched_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, 404, ?, ?)
		ON CONFLICT(cache_key) DO UPDATE SET
			blob_sha256 = NULL,
			status_code = 404,
			fetched_at = excluded.fetched_at,
			expires_at = excluded.expires_at
	`, asset.CacheKey, asset.GameID, asset.Provider, asset.Endpoint, nullStr(asset.ProviderGameID),
		asset.MediaType, nullStr(asset.Region), asset.FetchedAt, asset.ExpiresAt)
	return err
}

// CommitMediaFromReader downloads from r into <media_dir>/tmp/, sniffs the first 512 bytes
// to reject NOMEDIA/HTML/error bodies, computes sha256/crc32/md5/sha1 in one pass, enforces
// maxFileBytes via LimitReader(max+1), and atomically commits into extensionless CAS + SQLite.
func (c *MediaCAS) CommitMediaFromReader(
	ctx context.Context,
	r io.Reader,
	headerContentType string,
	maxFileBytes int64,
	categoryHint string,
	asset MetaCommitInfo,
) (*MediaAsset, error) {
	// Read first 512 bytes for sniffing & ScreenScraper text-sentinel detection.
	sniffBuf := make([]byte, 512)
	n, readErr := io.ReadFull(r, sniffBuf)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return nil, readErr
	}
	head := sniffBuf[:n]
	if len(head) == 0 {
		return nil, ErrMediaInvalidBody
	}

	if err := validateMediaHead(head, headerContentType); err != nil {
		return nil, err
	}

	contentType := resolveContentType(headerContentType, head)
	category := ClassifyMediaCategory(asset.Endpoint, asset.MediaType, contentType, categoryHint)

	tmpFile, err := os.CreateTemp(c.tmpDir, "cas-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("create cas temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		_ = tmpFile.Close()
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	sha256H := sha256.New()
	crc32H := crc32.NewIEEE()
	md5H := md5.New()
	sha1H := sha1.New()
	mw := io.MultiWriter(tmpFile, sha256H, crc32H, md5H, sha1H)

	combined := io.MultiReader(bytes.NewReader(head), r)
	var src io.Reader = combined
	if maxFileBytes > 0 {
		src = io.LimitReader(combined, maxFileBytes+1)
	}

	written, err := io.Copy(mw, src)
	if err != nil {
		return nil, err
	}
	if maxFileBytes > 0 && written > maxFileBytes {
		return nil, ErrMediaTooLarge
	}
	if err := tmpFile.Close(); err != nil {
		return nil, err
	}

	sha256Hex := hex.EncodeToString(sha256H.Sum(nil))
	crc32Hex := fmt.Sprintf("%08X", crc32H.Sum32())
	md5Hex := hex.EncodeToString(md5H.Sum(nil))
	sha1Hex := hex.EncodeToString(sha1H.Sum(nil))

	dstPath, err := c.BlobPath(sha256Hex)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return nil, fmt.Errorf("create cas shard dir: %w", err)
	}

	now := time.Now().UTC().Unix()
	lock := c.bucketFor(sha256Hex)
	lock.Lock()
	defer lock.Unlock()

	if err := os.Rename(tmpPath, dstPath); err != nil {
		return nil, fmt.Errorf("atomic rename into cas: %w", err)
	}
	cleanupTmp = false

	tx, err := c.store.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO media_blobs (
			sha256, crc32, md5, sha1, media_category, content_type,
			size_bytes, created_at, last_accessed_at, access_count
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(sha256) DO UPDATE SET
			last_accessed_at = excluded.last_accessed_at,
			access_count = media_blobs.access_count + 1
	`, sha256Hex, crc32Hex, md5Hex, sha1Hex, category, contentType, written, now, now); err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO media_assets (
			cache_key, game_id, provider, endpoint, provider_game_id,
			media_type, region, blob_sha256, status_code, fetched_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 200, ?, NULL)
		ON CONFLICT(cache_key) DO UPDATE SET
			game_id = COALESCE(excluded.game_id, media_assets.game_id),
			blob_sha256 = excluded.blob_sha256,
			status_code = 200,
			fetched_at = excluded.fetched_at,
			expires_at = NULL
	`, asset.CacheKey, asset.GameID, asset.Provider, asset.Endpoint, nullStr(asset.ProviderGameID),
		asset.MediaType, nullStr(asset.Region), sha256Hex, now); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return &MediaAsset{
		CacheKey:       asset.CacheKey,
		GameID:         asset.GameID,
		Provider:       asset.Provider,
		Endpoint:       asset.Endpoint,
		ProviderGameID: asset.ProviderGameID,
		MediaType:      asset.MediaType,
		Region:         asset.Region,
		BlobSHA256:     sha256Hex,
		StatusCode:     http.StatusOK,
		FetchedAt:      now,
		Blob: &MediaBlob{
			SHA256:         sha256Hex,
			CRC32:          crc32Hex,
			MD5:            md5Hex,
			SHA1:           sha1Hex,
			MediaCategory:  category,
			ContentType:    contentType,
			SizeBytes:      written,
			CreatedAt:      now,
			LastAccessedAt: now,
			AccessCount:    1,
		},
	}, nil
}

// MetaCommitInfo holds logical asset descriptors for CommitMediaFromReader.
type MetaCommitInfo struct {
	CacheKey       string
	GameID         *int64
	Provider       string
	Endpoint       string
	ProviderGameID string
	MediaType      string
	Region         string
}

// OpenBlob opens a CAS blob file for reading under its bucket RLock.
// If the file is missing on disk, it self-heals by deleting the stale DB row and returns ErrBlobMissing.
func (c *MediaCAS) OpenBlob(ctx context.Context, sha256Hex string) (*os.File, error) {
	path, err := c.BlobPath(sha256Hex)
	if err != nil {
		return nil, err
	}
	lock := c.bucketFor(sha256Hex)
	lock.RLock()
	f, err := os.Open(path)
	lock.RUnlock()
	if err == nil {
		return f, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		// Re-check under bucket write lock to avoid TOCTOU deleting a concurrently committed blob.
		lock.Lock()
		if f2, err2 := os.Open(path); err2 == nil {
			lock.Unlock()
			return f2, nil
		} else if errors.Is(err2, os.ErrNotExist) {
			if _, derr := c.store.writeDB.ExecContext(ctx, `DELETE FROM media_blobs WHERE sha256 = ?`, sha256Hex); derr != nil {
				c.logger.Warn("failed to self-heal missing media_blobs row", "sha256", sha256Hex, "error", derr)
			}
		}
		lock.Unlock()
		return nil, ErrBlobMissing
	}
	return nil, err
}

// SweepLRU flushes buffered hit touches first, then evicts oldest blobs per category
// when total category bytes exceed policy.MaxBytes. Only unlinks disk files when
// SQLite RowsAffected() == 1 (guarding against concurrent touches).
func (c *MediaCAS) SweepLRU(ctx context.Context, flusher *HitFlusher, policies map[string]config.MediaPolicyConfig) (int, error) {
	if flusher != nil {
		if err := flusher.Flush(ctx); err != nil {
			return 0, fmt.Errorf("flush hits before lru sweep: %w", err)
		}
	}

	evicted := 0
	for category, policy := range policies {
		if !policy.Enabled || policy.MaxBytes <= 0 || strings.ToLower(policy.Eviction) != "lru" {
			continue
		}
		var totalBytes int64
		if err := c.store.readDB.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(size_bytes), 0) FROM media_blobs WHERE media_category = ?
		`, category).Scan(&totalBytes); err != nil {
			return evicted, err
		}
		if totalBytes <= policy.MaxBytes {
			continue
		}

		rows, err := c.store.readDB.QueryContext(ctx, `
			SELECT sha256, size_bytes, last_accessed_at
			FROM media_blobs
			WHERE media_category = ?
			ORDER BY last_accessed_at ASC
		`, category)
		if err != nil {
			return evicted, err
		}

		type victim struct {
			sha      string
			size     int64
			accessed int64
		}
		var victims []victim
		excess := totalBytes - policy.MaxBytes
		var planned int64
		for rows.Next() && planned < excess {
			var v victim
			if err := rows.Scan(&v.sha, &v.size, &v.accessed); err != nil {
				_ = rows.Close()
				return evicted, err
			}
			victims = append(victims, v)
			planned += v.size
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return evicted, err
		}
		if err := rows.Close(); err != nil {
			return evicted, err
		}

		for _, v := range victims {
			if ctx.Err() != nil {
				return evicted, ctx.Err()
			}
			path, err := c.BlobPath(v.sha)
			if err != nil {
				continue
			}
			lock := c.bucketFor(v.sha)
			lock.Lock()
			res, err := c.store.writeDB.ExecContext(ctx, `
				DELETE FROM media_blobs WHERE sha256 = ? AND last_accessed_at <= ?
			`, v.sha, v.accessed)
			if err != nil {
				lock.Unlock()
				return evicted, fmt.Errorf("evict media_blob %s: %w", v.sha, err)
			}
			n, raErr := res.RowsAffected()
			if raErr != nil {
				lock.Unlock()
				return evicted, fmt.Errorf("rows affected evicting media_blob %s: %w", v.sha, raErr)
			}
			if n == 1 {
				if remErr := os.Remove(path); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
					c.logger.Warn("failed to unlink evicted media blob", "sha256", v.sha, "error", remErr)
				}
				evicted++
			}
			lock.Unlock()
		}
	}
	return evicted, nil
}

// ClassifyMediaCategory determines "image", "video", or "manual" from endpoint, media_type, and Content-Type.
func ClassifyMediaCategory(endpoint, mediaType, contentType, fallback string) string {
	ep := strings.ToLower(endpoint)
	mt := strings.ToLower(mediaType)
	ct := strings.ToLower(contentType)

	if strings.Contains(ep, "video") || strings.HasPrefix(mt, "video") || strings.HasPrefix(ct, "video/") {
		return "video"
	}
	if strings.HasPrefix(mt, "manuel") || strings.HasPrefix(mt, "manual") || strings.Contains(ct, "application/pdf") {
		return "manual"
	}
	if strings.HasPrefix(ct, "image/") {
		return "image"
	}
	if fallback != "" {
		return fallback
	}
	return "image"
}

func validateMediaHead(head []byte, headerCT string) error {
	trimmed := strings.TrimSpace(string(head))
	upper := strings.ToUpper(trimmed)

	// ScreenScraper returns HTTP 200 with literal "NOMEDIA" when media does not exist.
	if upper == "NOMEDIA" || strings.HasPrefix(upper, "NOMEDIA") {
		return ErrMediaNotFoundBody
	}
	// Never cache ScreenScraper text status sentinels or HTML/error pages.
	for _, sentinel := range []string{"CRCOK", "MD5OK", "SHA1OK", "ERREUR", "ERROR", "API CLOSED"} {
		if upper == sentinel || strings.HasPrefix(upper, sentinel) {
			return ErrMediaInvalidBody
		}
	}
	detected := strings.ToLower(http.DetectContentType(head))
	hdr := strings.ToLower(strings.TrimSpace(headerCT))
	if strings.HasPrefix(detected, "text/html") || strings.HasPrefix(hdr, "text/html") {
		return ErrMediaInvalidBody
	}
	if strings.HasPrefix(detected, "text/plain") && !strings.HasPrefix(hdr, "image/") && !strings.HasPrefix(hdr, "video/") && !strings.Contains(hdr, "pdf") {
		// Allow SVG images which sniff as text/plain or text/xml.
		if !strings.Contains(strings.ToLower(trimmed), "<svg") {
			return ErrMediaInvalidBody
		}
	}
	return nil
}

func resolveContentType(headerCT string, head []byte) string {
	hdr := strings.TrimSpace(strings.Split(headerCT, ";")[0])
	if hdr != "" && !strings.EqualFold(hdr, "application/octet-stream") {
		return hdr
	}
	return http.DetectContentType(head)
}

func scanMediaAssetRow(row *sql.Row) (*MediaAsset, error) {
	var (
		a         MediaAsset
		gameID    sql.NullInt64
		expiresAt sql.NullInt64
		blob      MediaBlob
	)
	err := row.Scan(
		&a.CacheKey, &gameID, &a.Provider, &a.Endpoint, &a.ProviderGameID,
		&a.MediaType, &a.Region, &a.BlobSHA256,
		&a.StatusCode, &a.FetchedAt, &expiresAt,
		&blob.CRC32, &blob.MD5, &blob.SHA1,
		&blob.MediaCategory, &blob.ContentType,
		&blob.SizeBytes, &blob.CreatedAt, &blob.LastAccessedAt, &blob.AccessCount,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if gameID.Valid {
		v := gameID.Int64
		a.GameID = &v
	}
	if expiresAt.Valid {
		v := expiresAt.Int64
		a.ExpiresAt = &v
	}
	if a.BlobSHA256 != "" {
		blob.SHA256 = a.BlobSHA256
		a.Blob = &blob
	}
	return &a, nil
}

func scanMediaAssetRows(rows *sql.Rows) (*MediaAsset, error) {
	var (
		a         MediaAsset
		gameID    sql.NullInt64
		expiresAt sql.NullInt64
		blob      MediaBlob
	)
	if err := rows.Scan(
		&a.CacheKey, &gameID, &a.Provider, &a.Endpoint, &a.ProviderGameID,
		&a.MediaType, &a.Region, &a.BlobSHA256,
		&a.StatusCode, &a.FetchedAt, &expiresAt,
		&blob.CRC32, &blob.MD5, &blob.SHA1,
		&blob.MediaCategory, &blob.ContentType,
		&blob.SizeBytes, &blob.CreatedAt, &blob.LastAccessedAt, &blob.AccessCount,
	); err != nil {
		return nil, err
	}
	if gameID.Valid {
		v := gameID.Int64
		a.GameID = &v
	}
	if expiresAt.Valid {
		v := expiresAt.Int64
		a.ExpiresAt = &v
	}
	if a.BlobSHA256 != "" {
		blob.SHA256 = a.BlobSHA256
		a.Blob = &blob
	}
	return &a, nil
}
