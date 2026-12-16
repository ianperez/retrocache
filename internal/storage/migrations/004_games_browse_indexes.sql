-- Covering sort indexes for paginated catalog browsing (GET /v1/games)
-- Avoids full-table TEMP B-TREE sorts across 250k+ canonical games.
CREATE INDEX IF NOT EXISTS idx_games_title_nocase
    ON games(canonical_title COLLATE NOCASE ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_games_system_title_nocase
    ON games(system_slug, canonical_title COLLATE NOCASE ASC, id ASC);
