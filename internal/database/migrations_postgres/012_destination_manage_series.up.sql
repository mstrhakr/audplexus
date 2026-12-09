-- Per-destination switch for series collections and series/franchise tags.
-- TRUE (default) keeps the existing behaviour; FALSE leaves them to the user.
ALTER TABLE library_destinations ADD COLUMN manage_series BOOLEAN NOT NULL DEFAULT TRUE;
