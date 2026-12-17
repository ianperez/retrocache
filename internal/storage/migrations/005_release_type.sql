-- Add canonical write-time release_type classification to games and covering sort indexes.
ALTER TABLE games ADD COLUMN release_type TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_games_release_type_title
    ON games(release_type, canonical_title COLLATE NOCASE ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_games_system_release_type_title
    ON games(system_slug, release_type, canonical_title COLLATE NOCASE ASC, id ASC);
