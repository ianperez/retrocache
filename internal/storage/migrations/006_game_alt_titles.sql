-- 006_game_alt_titles.sql: Indexed normalized alternate titles for regional/alias merge matching
CREATE TABLE IF NOT EXISTS game_alt_titles (
    game_id          INTEGER NOT NULL REFERENCES games(id) ON DELETE CASCADE,
    system_slug      TEXT NOT NULL,
    normalized_title TEXT NOT NULL,
    PRIMARY KEY (game_id, normalized_title)
);

CREATE INDEX IF NOT EXISTS idx_game_alt_titles_lookup
    ON game_alt_titles(system_slug, normalized_title);
