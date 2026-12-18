DROP INDEX idx_books_auto_queue_discovery;

ALTER TABLE books DROP COLUMN auto_queue_discovery_pending;
