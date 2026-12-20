package storage

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// SystemSummary describes a system with its cached game count.
type SystemSummary struct {
	Slug              string `json:"slug"`
	DisplayName       string `json:"display_name"`
	ScreenScraperID   *int   `json:"screenscraper_id,omitempty"`
	LibretroName      string `json:"libretro_name,omitempty"`
	LaunchBoxPlatform string `json:"launchbox_platform,omitempty"`
	IGDBPlatformID    *int   `json:"igdb_platform_id,omitempty"`
	GameCount         int64  `json:"game_count"`
}

// ProviderState stores persisted quota and circuit-breaker state for an upstream provider.
type ProviderState struct {
	Provider          string `json:"provider"`
	RequestsToday     int    `json:"requests_today"`
	MaxRequestsPerDay int    `json:"max_requests_per_day"`
	MaxThreads        int    `json:"max_threads"`
	BreakerUntil      int64  `json:"breaker_until"`
	BreakerReason     string `json:"breaker_reason,omitempty"`
	UpdatedAt         int64  `json:"updated_at"`
}

// StorageStats aggregates database and media storage metrics for /v1/stats.
type StorageStats struct {
	GamesCount           int64            `json:"games_count"`
	RomHashesCount       int64            `json:"rom_hashes_count"`
	RawResponsesCount    int64            `json:"raw_responses_count"`
	RawResponseHitsTotal int64            `json:"raw_response_hits_total"`
	MediaBlobsCount      int64            `json:"media_blobs_count"`
	MediaBytesByCategory map[string]int64 `json:"media_bytes_by_category"`
	GamesBySource        map[string]int64 `json:"games_by_source"`
	RomHashesBySource    map[string]int64 `json:"rom_hashes_by_source"`
	MediaAssetsBySource  map[string]int64 `json:"media_assets_by_source"`
}

// ListSystems returns all known systems alongside cached canonical game counts.
func (s *Store) ListSystems(ctx context.Context) ([]SystemSummary, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT
			s.slug, s.display_name, s.screenscraper_id,
			COALESCE(s.libretro_name, ''), COALESCE(s.launchbox_platform, ''),
			s.igdb_platform_id, COUNT(g.id) AS game_count
		FROM systems s
		LEFT JOIN games g ON g.system_slug = s.slug
		GROUP BY s.slug
		ORDER BY s.slug ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SystemSummary
	for rows.Next() {
		var (
			item   SystemSummary
			ssID   sql.NullInt64
			igdbID sql.NullInt64
		)
		if err := rows.Scan(&item.Slug, &item.DisplayName, &ssID, &item.LibretroName, &item.LaunchBoxPlatform, &igdbID, &item.GameCount); err != nil {
			return nil, err
		}
		if ssID.Valid {
			v := int(ssID.Int64)
			item.ScreenScraperID = &v
		}
		if igdbID.Valid {
			v := int(igdbID.Int64)
			item.IGDBPlatformID = &v
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// GetProviderState loads persisted quota/breaker state for provider.
func (s *Store) GetProviderState(ctx context.Context, provider string) (*ProviderState, error) {
	var st ProviderState
	err := s.readDB.QueryRowContext(ctx, `
		SELECT provider, requests_today, max_requests_per_day, max_threads, breaker_until, breaker_reason, updated_at
		FROM provider_state WHERE provider = ?
	`, provider).Scan(&st.Provider, &st.RequestsToday, &st.MaxRequestsPerDay, &st.MaxThreads, &st.BreakerUntil, &st.BreakerReason, &st.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &st, nil
}

// SaveProviderState persists quota/breaker state for provider across restarts.
func (s *Store) SaveProviderState(ctx context.Context, st ProviderState) error {
	if st.UpdatedAt == 0 {
		st.UpdatedAt = time.Now().UTC().Unix()
	}
	_, err := s.writeDB.ExecContext(ctx, `
		INSERT INTO provider_state (provider, requests_today, max_requests_per_day, max_threads, breaker_until, breaker_reason, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(provider) DO UPDATE SET
			requests_today = excluded.requests_today,
			max_requests_per_day = excluded.max_requests_per_day,
			max_threads = excluded.max_threads,
			breaker_until = excluded.breaker_until,
			breaker_reason = excluded.breaker_reason,
			updated_at = excluded.updated_at
	`, st.Provider, st.RequestsToday, st.MaxRequestsPerDay, st.MaxThreads, st.BreakerUntil, st.BreakerReason, st.UpdatedAt)
	return err
}

// GetStorageStats returns aggregate counts, per-source catalog breakdowns, and media disk usage grouped by category.
func (s *Store) GetStorageStats(ctx context.Context) (*StorageStats, error) {
	gamesBySource, gamesTotal, err := scanCountByKey(ctx, s.readDB, `SELECT source_priority, COUNT(1) FROM games GROUP BY source_priority`)
	if err != nil {
		return nil, err
	}
	hashesBySource, hashesTotal, err := scanCountByKey(ctx, s.readDB, `SELECT source, COUNT(1) FROM rom_hashes GROUP BY source`)
	if err != nil {
		return nil, err
	}
	mediaBySource, _, err := scanCountByKey(ctx, s.readDB, `SELECT provider, COUNT(1) FROM media_assets WHERE status_code = 200 AND blob_sha256 IS NOT NULL GROUP BY provider`)
	if err != nil {
		return nil, err
	}

	stats := &StorageStats{
		GamesCount:           gamesTotal,
		RomHashesCount:       hashesTotal,
		MediaBytesByCategory: map[string]int64{},
		GamesBySource:        gamesBySource,
		RomHashesBySource:    hashesBySource,
		MediaAssetsBySource:  mediaBySource,
	}

	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(1), COALESCE(SUM(hit_count), 0) FROM provider_responses`).Scan(&stats.RawResponsesCount, &stats.RawResponseHitsTotal); err != nil {
		return nil, err
	}
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM media_blobs`).Scan(&stats.MediaBlobsCount); err != nil {
		return nil, err
	}

	rows, err := s.readDB.QueryContext(ctx, `SELECT media_category, COALESCE(SUM(size_bytes), 0) FROM media_blobs GROUP BY media_category`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var cat string
		var sz int64
		if err := rows.Scan(&cat, &sz); err != nil {
			return nil, err
		}
		stats.MediaBytesByCategory[cat] = sz
	}
	return stats, rows.Err()
}

func scanCountByKey(ctx context.Context, db *sql.DB, query string) (map[string]int64, int64, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := map[string]int64{}
	var total int64
	for rows.Next() {
		var rawKey string
		var cnt int64
		if err := rows.Scan(&rawKey, &cnt); err != nil {
			return nil, 0, err
		}
		k := strings.ToLower(strings.TrimSpace(rawKey))
		if k == "" {
			k = "unknown"
		}
		out[k] += cnt
		total += cnt
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// PurgeExpired removes expired rows from provider_responses and media_assets.
func (s *Store) PurgeExpired(ctx context.Context, now time.Time) (int64, error) {
	cutoff := now.UTC().Unix()
	var total int64

	for _, table := range []string{"provider_responses", "media_assets"} {
		res, err := s.writeDB.ExecContext(ctx, `DELETE FROM `+table+` WHERE expires_at IS NOT NULL AND expires_at < ?`, cutoff)
		if err != nil {
			return total, err
		}
		if n, err := res.RowsAffected(); err == nil {
			total += n
		}
	}
	return total, nil
}
