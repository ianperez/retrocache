-- 003_per_system_provider_ids.sql: Scope IGDB and SteamGridDB unique indexes per system
-- because IGDB and SteamGridDB assign a single game ID across multi-platform releases
-- (e.g. Chrono Trigger on SNES, PS1, and NDS), whereas RetroCache stores one row per (system_slug, title).

DROP INDEX IF EXISTS uq_games_igdb;
DROP INDEX IF EXISTS uq_games_steamgriddb;

CREATE UNIQUE INDEX IF NOT EXISTS uq_games_system_igdb
    ON games(system_slug, igdb_id) WHERE igdb_id IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS uq_games_system_steamgriddb
    ON games(system_slug, steamgriddb_id) WHERE steamgriddb_id IS NOT NULL;
