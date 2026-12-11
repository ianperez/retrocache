-- 001_initial.sql: RetroCache core schema (SQLite WAL + FTS5, Unix INTEGER UTC timestamps)

-- 1. Raw provider HTTP response cache (exact ScreenScraper JSON/XML fidelity)
CREATE TABLE IF NOT EXISTS provider_responses (
    cache_key        TEXT PRIMARY KEY,
    provider         TEXT NOT NULL,
    endpoint         TEXT NOT NULL,
    output_format    TEXT NOT NULL,
    status_code      INTEGER NOT NULL,
    content_type     TEXT NOT NULL,
    body_zstd        BLOB NOT NULL,
    provider_game_id TEXT,
    game_id          INTEGER REFERENCES games(id) ON DELETE SET NULL,
    system_id        TEXT,
    fetched_at       INTEGER NOT NULL,
    expires_at       INTEGER,
    last_hit_at      INTEGER NOT NULL,
    hit_count        INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_provider_resp_game
    ON provider_responses(provider, endpoint, provider_game_id, output_format);
CREATE INDEX IF NOT EXISTS idx_provider_resp_game_id
    ON provider_responses(game_id) WHERE game_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_provider_resp_expires
    ON provider_responses(expires_at) WHERE expires_at IS NOT NULL;

-- 2. Unified system taxonomy
CREATE TABLE IF NOT EXISTS systems (
    slug                TEXT PRIMARY KEY,
    display_name        TEXT NOT NULL,
    screenscraper_id    INTEGER UNIQUE,
    libretro_name       TEXT,
    launchbox_platform  TEXT,
    igdb_platform_id    INTEGER
);

-- 3. Canonical game records (merged across ScreenScraper, LaunchBox, Libretro, ES-DE, IGDB)
CREATE TABLE IF NOT EXISTS games (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    system_slug         TEXT NOT NULL REFERENCES systems(slug),
    canonical_title     TEXT NOT NULL,
    normalized_title    TEXT NOT NULL,
    alt_titles_json     TEXT NOT NULL DEFAULT '[]',
    alt_titles_text     TEXT NOT NULL DEFAULT '',
    description         TEXT NOT NULL DEFAULT '',
    release_date        TEXT,
    developer           TEXT,
    publisher           TEXT,
    genres_json         TEXT NOT NULL DEFAULT '[]',
    players             TEXT,
    rating              REAL,
    region              TEXT,
    screenscraper_id    INTEGER UNIQUE,
    launchbox_id        INTEGER,
    igdb_id             INTEGER,
    steamgriddb_id      INTEGER,
    source_priority     TEXT NOT NULL,
    field_sources_json  TEXT NOT NULL DEFAULT '{}',
    provider_fetched_at TEXT NOT NULL DEFAULT '{}',
    updated_at          INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_games_system ON games(system_slug);
CREATE INDEX IF NOT EXISTS idx_games_norm_title ON games(system_slug, normalized_title);
CREATE UNIQUE INDEX IF NOT EXISTS uq_games_launchbox
    ON games(launchbox_id) WHERE launchbox_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_games_igdb
    ON games(igdb_id) WHERE igdb_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_games_steamgriddb
    ON games(steamgriddb_id) WHERE steamgriddb_id IS NOT NULL;

-- 4. Multi-hash & filename alias index (cross-device / cross-hash cache hits)
CREATE TABLE IF NOT EXISTS rom_hashes (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    game_id         INTEGER NOT NULL REFERENCES games(id) ON DELETE CASCADE,
    system_slug     TEXT NOT NULL REFERENCES systems(slug),
    crc32           TEXT,
    md5             TEXT,
    sha1            TEXT,
    rom_size        INTEGER,
    rom_filename    TEXT,
    source          TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_rom_hashes_dedup ON rom_hashes(
    game_id, system_slug,
    COALESCE(crc32, ''), COALESCE(md5, ''), COALESCE(sha1, ''),
    COALESCE(rom_filename, ''), source
);
CREATE INDEX IF NOT EXISTS idx_rom_crc ON rom_hashes(crc32, system_slug);
CREATE INDEX IF NOT EXISTS idx_rom_md5 ON rom_hashes(md5, system_slug);
CREATE INDEX IF NOT EXISTS idx_rom_sha1 ON rom_hashes(sha1, system_slug);
CREATE INDEX IF NOT EXISTS idx_rom_name ON rom_hashes(rom_filename, system_slug);

-- 5. Full-text search + sync triggers (external-content FTS5 matching exact column names)
CREATE VIRTUAL TABLE IF NOT EXISTS games_fts USING fts5(
    canonical_title,
    alt_titles_text,
    description,
    content='games',
    content_rowid='id'
);
CREATE TRIGGER IF NOT EXISTS games_fts_ai AFTER INSERT ON games BEGIN
    INSERT INTO games_fts(rowid, canonical_title, alt_titles_text, description)
    VALUES (new.id, new.canonical_title, new.alt_titles_text, new.description);
END;
CREATE TRIGGER IF NOT EXISTS games_fts_ad AFTER DELETE ON games BEGIN
    INSERT INTO games_fts(games_fts, rowid, canonical_title, alt_titles_text, description)
    VALUES ('delete', old.id, old.canonical_title, old.alt_titles_text, old.description);
END;
CREATE TRIGGER IF NOT EXISTS games_fts_au AFTER UPDATE OF canonical_title, alt_titles_text, description ON games BEGIN
    INSERT INTO games_fts(games_fts, rowid, canonical_title, alt_titles_text, description)
    VALUES ('delete', old.id, old.canonical_title, old.alt_titles_text, old.description);
    INSERT INTO games_fts(rowid, canonical_title, alt_titles_text, description)
    VALUES (new.id, new.canonical_title, new.alt_titles_text, new.description);
END;

-- 6. Content-Addressed Media Blobs (extensionless, multi-hashed for O(1) CRCOK/MD5OK/SHA1OK)
CREATE TABLE IF NOT EXISTS media_blobs (
    sha256           TEXT PRIMARY KEY,
    crc32            TEXT NOT NULL,
    md5              TEXT NOT NULL,
    sha1             TEXT NOT NULL,
    media_category   TEXT NOT NULL,
    content_type     TEXT NOT NULL,
    size_bytes       INTEGER NOT NULL,
    created_at       INTEGER NOT NULL,
    last_accessed_at INTEGER NOT NULL,
    access_count     INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX IF NOT EXISTS idx_blobs_lru ON media_blobs(media_category, last_accessed_at);

-- 7. Logical media mappings (game/provider query -> CAS blob)
CREATE TABLE IF NOT EXISTS media_assets (
    cache_key        TEXT PRIMARY KEY,
    game_id          INTEGER REFERENCES games(id) ON DELETE SET NULL,
    provider         TEXT NOT NULL,
    endpoint         TEXT NOT NULL,
    provider_game_id TEXT,
    media_type       TEXT NOT NULL,
    region           TEXT,
    blob_sha256      TEXT REFERENCES media_blobs(sha256) ON DELETE CASCADE,
    status_code      INTEGER NOT NULL DEFAULT 200,
    fetched_at       INTEGER NOT NULL,
    expires_at       INTEGER
);
CREATE INDEX IF NOT EXISTS idx_media_game ON media_assets(game_id, media_type);
CREATE INDEX IF NOT EXISTS idx_media_assets_blob ON media_assets(blob_sha256);
CREATE INDEX IF NOT EXISTS idx_media_assets_expires
    ON media_assets(expires_at) WHERE expires_at IS NOT NULL;

-- 8. Persisted upstream quota & circuit-breaker state (survives container restarts)
CREATE TABLE IF NOT EXISTS provider_state (
    provider             TEXT PRIMARY KEY,
    requests_today       INTEGER NOT NULL DEFAULT 0,
    max_requests_per_day INTEGER NOT NULL DEFAULT 0,
    max_threads          INTEGER NOT NULL DEFAULT 1,
    breaker_until        INTEGER NOT NULL DEFAULT 0,
    breaker_reason       TEXT NOT NULL DEFAULT '',
    updated_at           INTEGER NOT NULL
);
