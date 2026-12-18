package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

var ErrExclusionHoldUnavailable = errors.New("selection is unavailable or its hold has expired")

// autoDownloadStore shares transaction logic between the two SQL backends.
type autoDownloadStore struct {
	db       *sql.DB
	postgres bool
}

const exclusionBatchSize = 400

func exclusionIDs(ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("empty book selection")
	}
	ids = append([]int64(nil), ids...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for i, id := range ids {
		if id <= 0 || (i > 0 && id == ids[i-1]) {
			return nil, fmt.Errorf("invalid book selection")
		}
	}
	return ids, nil
}

func idBatch(ids []int64) (string, []interface{}) {
	placeholders := make([]string, len(ids))
	args := make([]interface{}, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	return strings.Join(placeholders, ","), args
}

func (s autoDownloadStore) query(query string) string {
	if !s.postgres {
		return query
	}
	var b strings.Builder
	n := 1
	for _, c := range query {
		if c == '?' {
			fmt.Fprintf(&b, "$%d", n)
			n++
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func (s autoDownloadStore) lockBooks(ctx context.Context, tx *sql.Tx, where string, args ...interface{}) error {
	if !s.postgres {
		return nil
	}
	rows, err := tx.QueryContext(ctx, s.query(`SELECT id FROM books WHERE `+where+` ORDER BY id FOR UPDATE`), args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	return rows.Close()
}

func (s *SQLiteDB) autoDownloadStore() autoDownloadStore { return autoDownloadStore{db: s.db} }
func (p *PostgresDB) autoDownloadStore() autoDownloadStore {
	return autoDownloadStore{db: p.db, postgres: true}
}

func (s *SQLiteDB) RequeueRateLimitedDownload(ctx context.Context, item *DownloadQueue, reason string) error {
	return s.autoDownloadStore().requeueRateLimitedDownload(ctx, item, reason)
}

func (p *PostgresDB) RequeueRateLimitedDownload(ctx context.Context, item *DownloadQueue, reason string) error {
	return p.autoDownloadStore().requeueRateLimitedDownload(ctx, item, reason)
}

func (s autoDownloadStore) requeueRateLimitedDownload(ctx context.Context, item *DownloadQueue, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin rate-limit requeue: %w", err)
	}
	defer tx.Rollback()
	if err := s.lockBooks(ctx, tx, "id = ?", item.BookID); err != nil {
		return fmt.Errorf("lock rate-limited book: %w", err)
	}
	now := time.Now()
	result, err := tx.ExecContext(ctx, s.query(`UPDATE books SET status = ?, updated_at = ?
		WHERE id = ? AND status IN (?, ?)`), BookStatusQueued, now, item.BookID, BookStatusQueued, BookStatusDownloading)
	if err != nil {
		return fmt.Errorf("restore rate-limited book: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return fmt.Errorf("check rate-limited book: %w", err)
		}
		return fmt.Errorf("rate-limited book changed state")
	}
	result, err = tx.ExecContext(ctx, s.query(`UPDATE download_queue
		SET status = ?, progress = 0, error = ?, started_at = NULL, completed_at = NULL, updated_at = ?
		WHERE id = ? AND book_id = ? AND status = ?`),
		DownloadStatusPending, reason, now, item.ID, item.BookID, DownloadStatusActive)
	if err != nil {
		return fmt.Errorf("requeue rate-limited download: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return fmt.Errorf("check rate-limited download: %w", err)
		}
		return fmt.Errorf("rate-limited download changed state")
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit rate-limit requeue: %w", err)
	}
	return nil
}

func (s *SQLiteDB) ReconcileBookFile(ctx context.Context, observed *Book, status BookStatus, path string, size int64) (bool, error) {
	return s.autoDownloadStore().reconcileBookFile(ctx, observed, status, path, size)
}
func (p *PostgresDB) ReconcileBookFile(ctx context.Context, observed *Book, status BookStatus, path string, size int64) (bool, error) {
	return p.autoDownloadStore().reconcileBookFile(ctx, observed, status, path, size)
}
func (s autoDownloadStore) reconcileBookFile(ctx context.Context, observed *Book, status BookStatus, path string, size int64) (bool, error) {
	result, err := s.db.ExecContext(ctx, s.query(`UPDATE books SET status = ?, file_path = ?, file_size = ?, updated_at = ?
		WHERE id = ? AND status = ? AND file_path = ? AND file_size = ?`),
		status, path, size, time.Now(), observed.ID, observed.Status, observed.FilePath, observed.FileSize)
	if err != nil {
		return false, fmt.Errorf("reconcile book file: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check reconciled book file: %w", err)
	}
	return n == 1, nil
}

func (s *SQLiteDB) EnqueueAutomaticDownload(ctx context.Context, item *DownloadQueue) (bool, error) {
	return s.autoDownloadStore().enqueue(ctx, item, true)
}
func (p *PostgresDB) EnqueueAutomaticDownload(ctx context.Context, item *DownloadQueue) (bool, error) {
	return p.autoDownloadStore().enqueue(ctx, item, true)
}

func (s autoDownloadStore) enqueue(ctx context.Context, item *DownloadQueue, automatic bool) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin enqueue: %w", err)
	}
	defer tx.Rollback()

	query := `SELECT exclude_auto_download, status, exclusion_hold_until, exclusion_hold_token FROM books WHERE id = ?`
	args := []interface{}{item.BookID}
	if automatic {
		query += ` AND asin = ?`
		args = append(args, item.ASIN)
	}
	if s.postgres {
		query += ` FOR UPDATE`
	}
	var excluded bool
	var status BookStatus
	var holdUntil int64
	var holdToken string
	if err := tx.QueryRowContext(ctx, s.query(query), args...).Scan(&excluded, &status, &holdUntil, &holdToken); err != nil {
		return false, fmt.Errorf("load book for enqueue: %w", err)
	}
	if automatic && (excluded || status != BookStatusNew) {
		return false, nil
	}
	if automatic || strings.TrimSpace(string(item.Status)) == "" {
		item.Status = DownloadStatusPending
	}
	now := time.Now()
	deferredToken := ""
	if automatic && holdUntil > now.Unix() {
		deferredToken = holdToken
	}
	item.CreatedAt = now
	item.UpdatedAt = now
	err = tx.QueryRowContext(ctx, s.query(
		`INSERT INTO download_queue (book_id, asin, priority, status, created_at, updated_at, exclusion_hold_token)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (asin) WHERE status IN ('pending', 'active', 'reorganize', 'reorganizing') DO NOTHING
		 RETURNING id`),
		item.BookID, item.ASIN, item.Priority, item.Status, now, now, deferredToken).Scan(&item.ID)
	if errors.Is(err, sql.ErrNoRows) {
		if automatic {
			result, err := tx.ExecContext(ctx, s.query(
				`UPDATE books SET auto_queue_discovery_pending = FALSE
				 WHERE id = ? AND EXISTS (
				   SELECT 1 FROM download_queue
				   WHERE asin = ? AND status IN ('pending', 'active', 'reorganize', 'reorganizing')
				 )`), item.BookID, item.ASIN)
			if err != nil {
				return false, fmt.Errorf("clear accepted discovery: %w", err)
			}
			n, err := result.RowsAffected()
			if err != nil {
				return false, fmt.Errorf("check accepted discovery: %w", err)
			}
			if n > 0 {
				if err := tx.Commit(); err != nil {
					return false, fmt.Errorf("commit existing automatic download: %w", err)
				}
			}
		}
		if !automatic && item.Status == DownloadStatusPending {
			preserved, err := s.preserveDeferredManual(ctx, tx, item.BookID, item.ASIN, item.Priority)
			if err != nil {
				return false, fmt.Errorf("preserve manual download: %w", err)
			}
			if preserved {
				if err := tx.Commit(); err != nil {
					return false, fmt.Errorf("commit manual override: %w", err)
				}
			}
		}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("insert download: %w", err)
	}
	if item.Status == DownloadStatusPending {
		update := `UPDATE books SET status = ?, updated_at = ?`
		if automatic {
			update += `, auto_queue_discovery_pending = FALSE`
		}
		if _, err := tx.ExecContext(ctx, s.query(update+` WHERE id = ?`),
			BookStatusQueued, now, item.BookID); err != nil {
			return false, fmt.Errorf("mark download queued: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit enqueue: %w", err)
	}
	return true, nil
}

func (s autoDownloadStore) preserveDeferredManual(ctx context.Context, tx *sql.Tx, bookID int64, asin string, priority int) (bool, error) {
	result, err := tx.ExecContext(ctx, s.query(
		`UPDATE download_queue SET exclusion_hold_token = '',
		 priority = CASE WHEN priority < ? THEN ? ELSE priority END
		 WHERE book_id = ? AND asin = ? AND status = 'pending' AND exclusion_hold_token <> ''`),
		priority, priority, bookID, asin)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

func (s *SQLiteDB) PrepareDownloadExclusion(ctx context.Context, ids []int64, token string, expires time.Time) (*ExclusionPreview, error) {
	return s.autoDownloadStore().prepare(ctx, ids, token, expires)
}
func (p *PostgresDB) PrepareDownloadExclusion(ctx context.Context, ids []int64, token string, expires time.Time) (*ExclusionPreview, error) {
	return p.autoDownloadStore().prepare(ctx, ids, token, expires)
}

func (s autoDownloadStore) prepare(ctx context.Context, ids []int64, token string, expires time.Time) (*ExclusionPreview, error) {
	now := time.Now().Unix()
	if len(ids) == 0 || token == "" || expires.Unix() <= now {
		return nil, ErrExclusionHoldUnavailable
	}
	var err error
	ids, err = exclusionIDs(ids)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin exclusion hold: %w", err)
	}
	defer tx.Rollback()
	for start := 0; start < len(ids); start += exclusionBatchSize {
		end := min(start+exclusionBatchSize, len(ids))
		placeholders, bookArgs := idBatch(ids[start:end])
		if err := s.lockBooks(ctx, tx, `id IN (`+placeholders+`)`, bookArgs...); err != nil {
			return nil, fmt.Errorf("lock selected books: %w", err)
		}
		args := []interface{}{token, expires.Unix()}
		args = append(args, bookArgs...)
		args = append(args, now)
		result, err := tx.ExecContext(ctx, s.query(
			`UPDATE books SET exclusion_hold_token = ?, exclusion_hold_until = ?
			 WHERE id IN (`+placeholders+`) AND exclusion_hold_until <= ?`), args...)
		if err != nil {
			return nil, fmt.Errorf("hold selected books: %w", err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("check held book: %w", err)
		}
		if n != int64(end-start) {
			return nil, ErrExclusionHoldUnavailable
		}
		if _, err := tx.ExecContext(ctx, s.query(
			`UPDATE download_queue SET exclusion_hold_token = ''
			 WHERE status = 'pending' AND book_id IN (`+placeholders+`) AND exclusion_hold_token <> ''`), bookArgs...); err != nil {
			return nil, fmt.Errorf("release expired deferred downloads: %w", err)
		}
	}
	preview := &ExclusionPreview{Selected: len(ids), Active: []string{}}
	rows, err := tx.QueryContext(ctx, s.query(
		`SELECT q.status, b.id, b.title FROM download_queue q JOIN books b ON b.id = q.book_id
		 WHERE b.exclusion_hold_token = ? AND q.status IN ('pending', 'active', 'reorganizing')`), token)
	if err != nil {
		return nil, fmt.Errorf("inspect held downloads: %w", err)
	}
	for rows.Next() {
		var status DownloadStatus
		var bookID int64
		var title string
		if err := rows.Scan(&status, &bookID, &title); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan held download: %w", err)
		}
		if status == DownloadStatusPending {
			preview.Waiting++
		} else {
			preview.Active = append(preview.Active, title)
			preview.ActiveBookIDs = append(preview.ActiveBookIDs, bookID)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read held downloads: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close held downloads: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit exclusion hold: %w", err)
	}
	return preview, nil
}

func (s *SQLiteDB) FinishDownloadExclusion(ctx context.Context, token string, apply, remove bool) (int, error) {
	return s.autoDownloadStore().finish(ctx, token, apply, remove)
}
func (p *PostgresDB) FinishDownloadExclusion(ctx context.Context, token string, apply, remove bool) (int, error) {
	return p.autoDownloadStore().finish(ctx, token, apply, remove)
}

func (s autoDownloadStore) finish(ctx context.Context, token string, apply, remove bool) (int, error) {
	if token == "" {
		return 0, ErrExclusionHoldUnavailable
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin exclusion completion: %w", err)
	}
	defer tx.Rollback()
	if err := s.lockBooks(ctx, tx, `exclusion_hold_token = ?`, token); err != nil {
		return 0, fmt.Errorf("lock exclusion books: %w", err)
	}
	locked, err := tx.ExecContext(ctx, s.query(
		`UPDATE books SET exclusion_hold_until = exclusion_hold_until
		 WHERE exclusion_hold_token = ? AND exclusion_hold_until > ?`), token, time.Now().Unix())
	if err != nil {
		return 0, fmt.Errorf("lock exclusion hold: %w", err)
	}
	lockedCount, err := locked.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("check locked exclusion hold: %w", err)
	}
	var count int
	var expiry sql.NullInt64
	if err := tx.QueryRowContext(ctx, s.query(
		`SELECT COUNT(*), MIN(exclusion_hold_until) FROM books WHERE exclusion_hold_token = ?`), token).Scan(&count, &expiry); err != nil {
		return 0, fmt.Errorf("check exclusion hold: %w", err)
	}
	if count == 0 || int64(count) != lockedCount || !expiry.Valid || expiry.Int64 <= time.Now().Unix() {
		return 0, ErrExclusionHoldUnavailable
	}
	removed := 0
	if apply {
		rows, err := tx.QueryContext(ctx, s.query(
			`UPDATE download_queue SET status = 'cancelled', updated_at = ?
			 WHERE status = 'pending' AND book_id IN (SELECT id FROM books WHERE exclusion_hold_token = ?)
			   AND (? OR exclusion_hold_token = ?)
			 RETURNING book_id`), time.Now(), token, remove, token)
		if err != nil {
			return 0, fmt.Errorf("remove held downloads: %w", err)
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return 0, fmt.Errorf("scan removed download: %w", err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read removed downloads: %w", err)
		}
		if err := rows.Close(); err != nil {
			return 0, fmt.Errorf("close removed downloads: %w", err)
		}
		for start := 0; start < len(ids); start += exclusionBatchSize {
			end := min(start+exclusionBatchSize, len(ids))
			placeholders, bookArgs := idBatch(ids[start:end])
			args := []interface{}{BookStatusNew, time.Now()}
			args = append(args, bookArgs...)
			args = append(args, BookStatusQueued)
			if _, err := tx.ExecContext(ctx, s.query(`UPDATE books SET status = ?, updated_at = ? WHERE id IN (`+placeholders+`) AND status = ?`),
				args...); err != nil {
				return 0, fmt.Errorf("reset removed book: %w", err)
			}
		}
		removed = len(ids)
	}
	if !apply {
		if _, err := tx.ExecContext(ctx, s.query(
			`UPDATE download_queue SET exclusion_hold_token = '' WHERE exclusion_hold_token = ? AND status = 'pending'`), token); err != nil {
			return 0, fmt.Errorf("release deferred automatic downloads: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, s.query(
		`UPDATE books SET exclude_auto_download = CASE WHEN ? THEN TRUE ELSE exclude_auto_download END,
		 exclusion_hold_token = '', exclusion_hold_until = 0 WHERE exclusion_hold_token = ?`), apply, token); err != nil {
		return 0, fmt.Errorf("complete exclusion hold: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit exclusion completion: %w", err)
	}
	return removed, nil
}

func (s *SQLiteDB) RestoreAutomaticDownloads(ctx context.Context, ids []int64) ([]int64, error) {
	return s.autoDownloadStore().restore(ctx, ids)
}
func (p *PostgresDB) RestoreAutomaticDownloads(ctx context.Context, ids []int64) ([]int64, error) {
	return p.autoDownloadStore().restore(ctx, ids)
}

func (s autoDownloadStore) restore(ctx context.Context, ids []int64) ([]int64, error) {
	ids, err := exclusionIDs(ids)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin restore automatic downloads: %w", err)
	}
	defer tx.Rollback()
	var restored []int64
	for start := 0; start < len(ids); start += exclusionBatchSize {
		end := min(start+exclusionBatchSize, len(ids))
		placeholders, args := idBatch(ids[start:end])
		if err := s.lockBooks(ctx, tx, `id IN (`+placeholders+`)`, args...); err != nil {
			return nil, fmt.Errorf("lock restored books: %w", err)
		}
		rows, err := tx.QueryContext(ctx, s.query(`SELECT id, exclude_auto_download, exclusion_hold_until FROM books WHERE id IN (`+placeholders+`) ORDER BY id`), args...)
		if err != nil {
			return nil, fmt.Errorf("find excluded books: %w", err)
		}
		for rows.Next() {
			var id int64
			var excluded bool
			var holdUntil int64
			if err := rows.Scan(&id, &excluded, &holdUntil); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan excluded book: %w", err)
			}
			if holdUntil > time.Now().Unix() {
				rows.Close()
				return nil, ErrExclusionHoldUnavailable
			}
			if excluded {
				restored = append(restored, id)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read excluded books: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close excluded books: %w", err)
		}
		result, err := tx.ExecContext(ctx, s.query(`UPDATE books SET exclude_auto_download = FALSE WHERE id IN (`+placeholders+`)`), args...)
		if err != nil {
			return nil, fmt.Errorf("restore selected books: %w", err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("check restored books: %w", err)
		}
		if n != int64(end-start) {
			return nil, fmt.Errorf("some selected books no longer exist")
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit restored books: %w", err)
	}
	return restored, nil
}
