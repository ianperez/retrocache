-- 007_source_stats_indexes.sql: Indexes for per-source storage breakdowns in /v1/stats
CREATE INDEX IF NOT EXISTS idx_games_source_priority
    ON games(source_priority);

CREATE INDEX IF NOT EXISTS idx_rom_hashes_source
    ON rom_hashes(source);

CREATE INDEX IF NOT EXISTS idx_media_assets_provider_valid
    ON media_assets(provider)
    WHERE status_code = 200 AND blob_sha256 IS NOT NULL;
