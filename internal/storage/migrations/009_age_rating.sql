-- Migration 009: Store normalized, policy-neutral age ratings per canonical game.
-- Stores a deterministically sorted JSON array of canonical board codes
-- (e.g. ["CERO:B","ESRB:T","PEGI:12"]), defaulting to '[]' when unrated.

ALTER TABLE games ADD COLUMN age_ratings_json TEXT NOT NULL DEFAULT '[]';
