package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

var (
	zstdEncOnce sync.Once
	zstdDecOnce sync.Once
	zstdEnc     *zstd.Encoder
	zstdDec     *zstd.Decoder
)

func getZstdEncoder() *zstd.Encoder {
	zstdEncOnce.Do(func() {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
		if err != nil {
			panic(fmt.Errorf("init zstd encoder: %w", err))
		}
		zstdEnc = enc
	})
	return zstdEnc
}

func getZstdDecoder() *zstd.Decoder {
	zstdDecOnce.Do(func() {
		dec, err := zstd.NewReader(nil)
		if err != nil {
			panic(fmt.Errorf("init zstd decoder: %w", err))
		}
		zstdDec = dec
	})
	return zstdDec
}

// RawResponse represents a cached raw provider HTTP response (zstd-decompressed in memory).
type RawResponse struct {
	CacheKey       string
	Provider       string
	Endpoint       string
	OutputFormat   string
	StatusCode     int
	ContentType    string
	Body           []byte
	ProviderGameID string
	GameID         *int64
	SystemID       string
	FetchedAt      int64
	ExpiresAt      *int64
	LastHitAt      int64
	HitCount       int64

	// Joined from games when game_id is set (for dynamic freshness evaluation).
	GameSystemSlug  string
	GameReleaseDate string
}

// IsExpired reports whether a row with an explicit expires_at has expired.
func (r *RawResponse) IsExpired(now time.Time) bool {
	return r.ExpiresAt != nil && *r.ExpiresAt <= now.UTC().Unix()
}

// GetRawResponse retrieves a cached raw response by exact cache_key, joining game metadata for freshness checks.
func (s *Store) GetRawResponse(ctx context.Context, cacheKey string) (*RawResponse, error) {
	row := s.readDB.QueryRowContext(ctx, `
		SELECT
			pr.cache_key, pr.provider, pr.endpoint, pr.output_format,
			pr.status_code, pr.content_type, pr.body_zstd,
			COALESCE(pr.provider_game_id, ''), pr.game_id, COALESCE(pr.system_id, ''),
			pr.fetched_at, pr.expires_at, pr.last_hit_at, pr.hit_count,
			COALESCE(g.system_slug, ''), COALESCE(g.release_date, '')
		FROM provider_responses pr
		LEFT JOIN games g ON g.id = pr.game_id
		WHERE pr.cache_key = ?
	`, cacheKey)
	return scanRawResponse(row)
}

// FindRawByGameID looks up a cached 200 raw response by provider game ID and exact output format.
func (s *Store) FindRawByGameID(ctx context.Context, provider, endpoint, providerGameID, outputFormat string) (*RawResponse, error) {
	row := s.readDB.QueryRowContext(ctx, `
		SELECT
			pr.cache_key, pr.provider, pr.endpoint, pr.output_format,
			pr.status_code, pr.content_type, pr.body_zstd,
			COALESCE(pr.provider_game_id, ''), pr.game_id, COALESCE(pr.system_id, ''),
			pr.fetched_at, pr.expires_at, pr.last_hit_at, pr.hit_count,
			COALESCE(g.system_slug, ''), COALESCE(g.release_date, '')
		FROM provider_responses pr
		LEFT JOIN games g ON g.id = pr.game_id
		WHERE pr.provider = ? AND pr.endpoint = ? AND pr.provider_game_id = ? AND pr.output_format = ? AND pr.status_code = 200
		ORDER BY pr.fetched_at DESC
		LIMIT 1
	`, provider, endpoint, providerGameID, outputFormat)
	return scanRawResponse(row)
}

// FindRawByGameIDAnyFormat looks up the freshest cached 200 raw response for a game in any format (for JSON<->XML conversion).
func (s *Store) FindRawByGameIDAnyFormat(ctx context.Context, provider, endpoint, providerGameID string) (*RawResponse, error) {
	row := s.readDB.QueryRowContext(ctx, `
		SELECT
			pr.cache_key, pr.provider, pr.endpoint, pr.output_format,
			pr.status_code, pr.content_type, pr.body_zstd,
			COALESCE(pr.provider_game_id, ''), pr.game_id, COALESCE(pr.system_id, ''),
			pr.fetched_at, pr.expires_at, pr.last_hit_at, pr.hit_count,
			COALESCE(g.system_slug, ''), COALESCE(g.release_date, '')
		FROM provider_responses pr
		LEFT JOIN games g ON g.id = pr.game_id
		WHERE pr.provider = ? AND pr.endpoint = ? AND pr.provider_game_id = ? AND pr.status_code = 200
		ORDER BY pr.fetched_at DESC
		LIMIT 1
	`, provider, endpoint, providerGameID)
	return scanRawResponse(row)
}

func scanRawResponse(row *sql.Row) (*RawResponse, error) {
	var (
		r         RawResponse
		bodyZstd  []byte
		gameID    sql.NullInt64
		expiresAt sql.NullInt64
	)
	err := row.Scan(
		&r.CacheKey, &r.Provider, &r.Endpoint, &r.OutputFormat,
		&r.StatusCode, &r.ContentType, &bodyZstd,
		&r.ProviderGameID, &gameID, &r.SystemID,
		&r.FetchedAt, &expiresAt, &r.LastHitAt, &r.HitCount,
		&r.GameSystemSlug, &r.GameReleaseDate,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if gameID.Valid {
		v := gameID.Int64
		r.GameID = &v
	}
	if expiresAt.Valid {
		v := expiresAt.Int64
		r.ExpiresAt = &v
	}
	decoded, err := getZstdDecoder().DecodeAll(bodyZstd, nil)
	if err != nil {
		return nil, fmt.Errorf("decompress cached response %s: %w", r.CacheKey, err)
	}
	r.Body = decoded
	return &r, nil
}

// PutRawResponse compresses and upserts a scrubbed raw response into provider_responses.
func (s *Store) PutRawResponse(ctx context.Context, r *RawResponse) error {
	now := time.Now().UTC().Unix()
	if r.FetchedAt == 0 {
		r.FetchedAt = now
	}
	if r.LastHitAt == 0 {
		r.LastHitAt = now
	}
	compressed := getZstdEncoder().EncodeAll(r.Body, make([]byte, 0, len(r.Body)/2))

	var gameID any
	if r.GameID != nil {
		gameID = *r.GameID
	}
	var expiresAt any
	if r.ExpiresAt != nil {
		expiresAt = *r.ExpiresAt
	}
	var providerGameID any
	if r.ProviderGameID != "" {
		providerGameID = r.ProviderGameID
	}
	var systemID any
	if r.SystemID != "" {
		systemID = r.SystemID
	}

	_, err := s.writeDB.ExecContext(ctx, `
		INSERT INTO provider_responses (
			cache_key, provider, endpoint, output_format, status_code, content_type,
			body_zstd, provider_game_id, game_id, system_id, fetched_at, expires_at, last_hit_at, hit_count
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(cache_key) DO UPDATE SET
			status_code = excluded.status_code,
			content_type = excluded.content_type,
			body_zstd = excluded.body_zstd,
			provider_game_id = COALESCE(excluded.provider_game_id, provider_responses.provider_game_id),
			game_id = COALESCE(excluded.game_id, provider_responses.game_id),
			system_id = COALESCE(excluded.system_id, provider_responses.system_id),
			fetched_at = excluded.fetched_at,
			expires_at = excluded.expires_at,
			last_hit_at = excluded.last_hit_at
	`,
		r.CacheKey, r.Provider, r.Endpoint, r.OutputFormat, r.StatusCode, r.ContentType,
		compressed, providerGameID, gameID, systemID, r.FetchedAt, expiresAt, r.LastHitAt, r.HitCount,
	)
	return err
}
