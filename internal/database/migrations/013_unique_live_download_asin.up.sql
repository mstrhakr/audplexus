UPDATE download_queue
SET status = 'cancelled',
    error = 'duplicate live queue entry removed during migration',
    completed_at = COALESCE(completed_at, CURRENT_TIMESTAMP),
    updated_at = CURRENT_TIMESTAMP
WHERE status IN ('pending', 'active', 'reorganize', 'reorganizing')
  AND id NOT IN (
      SELECT MIN(id)
      FROM download_queue
      WHERE status IN ('pending', 'active', 'reorganize', 'reorganizing')
      GROUP BY asin
  );

CREATE UNIQUE INDEX idx_download_queue_live_asin
    ON download_queue(asin)
    WHERE status IN ('pending', 'active', 'reorganize', 'reorganizing');
