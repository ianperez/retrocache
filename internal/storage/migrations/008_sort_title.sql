ALTER TABLE games ADD COLUMN sort_title TEXT NOT NULL DEFAULT '';

UPDATE games
SET sort_title = CASE
    WHEN LOWER(SUBSTR(canonical_title, 1, 4)) = 'the '
         AND LENGTH(TRIM(SUBSTR(canonical_title, 5))) > 0
        THEN LTRIM(SUBSTR(canonical_title, 5))
    ELSE canonical_title
END;

DROP INDEX IF EXISTS idx_games_title_nocase;
DROP INDEX IF EXISTS idx_games_system_title_nocase;
DROP INDEX IF EXISTS idx_games_release_type_title;
DROP INDEX IF EXISTS idx_games_system_release_type_title;

CREATE INDEX IF NOT EXISTS idx_games_sort_title
    ON games(sort_title COLLATE NOCASE ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_games_system_sort_title
    ON games(system_slug, sort_title COLLATE NOCASE ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_games_release_type_sort_title
    ON games(release_type, sort_title COLLATE NOCASE ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_games_system_release_type_sort_title
    ON games(system_slug, release_type, sort_title COLLATE NOCASE ASC, id ASC);
