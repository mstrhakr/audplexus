ALTER TABLE books ADD COLUMN auto_queue_discovery_pending BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX idx_books_auto_queue_discovery
    ON books(status, release_date)
    WHERE auto_queue_discovery_pending = TRUE;
