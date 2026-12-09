-- Per-destination switch for series collections and series/franchise tags.
-- 1 (default) keeps the existing behaviour; 0 leaves them to the user.
ALTER TABLE library_destinations ADD COLUMN manage_series INTEGER NOT NULL DEFAULT 1;
