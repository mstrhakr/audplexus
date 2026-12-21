package database

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/sqlite"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	_ "modernc.org/sqlite"
)

// SQLiteDB implements Database using SQLite.
type SQLiteDB struct {
	db *sql.DB
}

// NewSQLite opens a SQLite database at the given path and returns a Database.
func NewSQLite(path string) (*SQLiteDB, error) {
	// modernc.org/sqlite reads PRAGMAs via the ?_pragma= URI param. The older
	// ?_foreign_keys=on syntax is silently ignored by this driver, so FK
	// CASCADE actions never fired before — preventing book_library_destinations
	// rows from being cleaned up on book delete (caught by PR-B's FK test).
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode%3DWAL&_pragma=foreign_keys%3DON")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	db.SetMaxOpenConns(1) // SQLite doesn't handle concurrent writes well
	return &SQLiteDB{db: db}, nil
}

func (s *SQLiteDB) Close() error {
	return s.db.Close()
}

func (s *SQLiteDB) Reset(ctx context.Context) error {
	tables := []string{"sessions", "users", "download_queue", "sync_history", "settings", "devices", "audible_accounts", "books"}
	for _, t := range tables {
		if _, err := s.db.ExecContext(ctx, "DELETE FROM "+t); err != nil {
			return fmt.Errorf("reset table %s: %w", t, err)
		}
	}
	return nil
}

func (s *SQLiteDB) Migrate() error {
	sourceDriver, err := iofs.New(migrations, "migrations")
	if err != nil {
		return fmt.Errorf("create migration source: %w", err)
	}
	dbDriver, err := sqlite.WithInstance(s.db, &sqlite.Config{})
	if err != nil {
		return fmt.Errorf("create migration db driver: %w", err)
	}
	m, err := migrate.NewWithInstance("iofs", sourceDriver, "sqlite", dbDriver)
	if err != nil {
		return fmt.Errorf("create migrator: %w", err)
	}
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return fmt.Errorf("run migrations: %w", err)
	}
	return nil
}

// --- Books ---

func (s *SQLiteDB) GetBook(ctx context.Context, id int64) (*Book, error) {
	return s.scanBook(s.db.QueryRowContext(ctx,
		`SELECT id, asin, title, author, author_asin, narrator, publisher, description,
		        duration, series, series_position, cover_url, purchase_date, release_date,
		        drm_type, status, unavailable_reason, file_path, file_size, exclude_auto_download,
		        auto_queue_discovery_pending, created_at, updated_at
		 FROM books WHERE id = ?`, id))
}

func (s *SQLiteDB) GetBookByASIN(ctx context.Context, asin string) (*Book, error) {
	return s.scanBook(s.db.QueryRowContext(ctx,
		`SELECT id, asin, title, author, author_asin, narrator, publisher, description,
		        duration, series, series_position, cover_url, purchase_date, release_date,
		        drm_type, status, unavailable_reason, file_path, file_size, exclude_auto_download,
		        auto_queue_discovery_pending, created_at, updated_at
		 FROM books WHERE asin = ?`, asin))
}

func (s *SQLiteDB) ListBooks(ctx context.Context, filter BookFilter) ([]Book, int, error) {
	where, args := buildBookWhere(filter)

	// Count
	var total int
	countQuery := "SELECT COUNT(*) FROM books" + where
	if err := s.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count books: %w", err)
	}

	// Query
	orderBy := " ORDER BY purchase_date DESC"
	if filter.SortBy != "" {
		col := sanitizeSortColumn(filter.SortBy)
		dir := "ASC"
		if strings.EqualFold(filter.SortDir, "desc") {
			dir = "DESC"
		}
		orderBy = fmt.Sprintf(" ORDER BY %s %s", col, dir)
	}

	limit := ""
	if filter.Limit > 0 {
		limit = fmt.Sprintf(" LIMIT %d", filter.Limit)
	}
	offset := ""
	if filter.Offset > 0 {
		offset = fmt.Sprintf(" OFFSET %d", filter.Offset)
	}

	query := `SELECT id, asin, title, author, author_asin, narrator, publisher, description,
	                 duration, series, series_position, cover_url, purchase_date, release_date,
	                 drm_type, status, unavailable_reason, file_path, file_size, exclude_auto_download,
	                 auto_queue_discovery_pending, created_at, updated_at
	          FROM books` + where + orderBy + limit + offset

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list books: %w", err)
	}
	defer rows.Close()

	var books []Book
	for rows.Next() {
		b, err := s.scanBookRow(rows)
		if err != nil {
			return nil, 0, err
		}
		books = append(books, *b)
	}
	return books, total, rows.Err()
}

// CountBooksByStatus runs a single GROUP BY to return every status
// bucket's row count. The library page's filter tabs used to make 7
// independent LIMIT-1 counts which was 7x what we actually needed.
func (s *SQLiteDB) CountBooksByStatus(ctx context.Context) (map[BookStatus]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM books GROUP BY status`)
	if err != nil {
		return nil, fmt.Errorf("count books by status: %w", err)
	}
	defer rows.Close()
	out := map[BookStatus]int{}
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, fmt.Errorf("scan status count: %w", err)
		}
		out[BookStatus(status)] = n
	}
	return out, rows.Err()
}

func (s *SQLiteDB) UpsertBook(ctx context.Context, book *Book) error {
	return s.upsertBook(ctx, book, false, nil)
}

func (s *SQLiteDB) UpsertBookFromSync(ctx context.Context, book *Book, observedStatus *BookStatus) error {
	return s.upsertBook(ctx, book, true, observedStatus)
}

func (s *SQLiteDB) upsertBook(ctx context.Context, book *Book, fromSync bool, observedStatus *BookStatus) error {
	now := time.Now()
	book.UpdatedAt = now
	if book.CreatedAt.IsZero() {
		book.CreatedAt = now
	}

	stateUpdate := `status=excluded.status, unavailable_reason=excluded.unavailable_reason,
		    file_path=excluded.file_path, file_size=excluded.file_size`
	args := []interface{}{
		book.ASIN, book.Title, book.Author, book.AuthorASIN, book.Narrator, book.Publisher,
		book.Description, book.Duration, book.Series, book.SeriesPosition, book.CoverURL,
		book.PurchaseDate, book.ReleaseDate, book.DRMType, book.Status, book.UnavailableReason,
		book.FilePath, book.FileSize, book.CreatedAt, book.UpdatedAt, book.AutoQueueDiscoveryPending,
	}
	if fromSync {
		stateUpdate = `status=CASE WHEN books.status = ? THEN excluded.status ELSE books.status END,
		    unavailable_reason=CASE WHEN books.status = ? THEN excluded.unavailable_reason ELSE books.unavailable_reason END,
		    file_path=books.file_path, file_size=books.file_size`
		args = append(args, observedStatus, observedStatus)
	}
	result, err := s.db.ExecContext(ctx, fmt.Sprintf(
		`INSERT INTO books (asin, title, author, author_asin, narrator, publisher, description,
		                    duration, series, series_position, cover_url, purchase_date, release_date,
		                    drm_type, status, unavailable_reason, file_path, file_size, created_at, updated_at,
		                    auto_queue_discovery_pending)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(asin) DO UPDATE SET
		    title=excluded.title, author=excluded.author, author_asin=excluded.author_asin,
		    narrator=excluded.narrator, publisher=excluded.publisher, description=excluded.description,
		    duration=excluded.duration, series=excluded.series, series_position=excluded.series_position,
		    cover_url=excluded.cover_url, purchase_date=excluded.purchase_date, release_date=excluded.release_date,
		    drm_type=excluded.drm_type, %s, updated_at=excluded.updated_at`, stateUpdate), args...)
	if err != nil {
		return fmt.Errorf("upsert book: %w", err)
	}

	if book.ID == 0 {
		id, _ := result.LastInsertId()
		book.ID = id
	}
	return nil
}

func (s *SQLiteDB) UpdateBookStatus(ctx context.Context, id int64, status BookStatus) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE books SET status = ?, updated_at = ? WHERE id = ?`,
		status, time.Now(), id)
	return err
}

func (s *SQLiteDB) DeleteBook(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM book_audible_accounts WHERE asin = (SELECT asin FROM books WHERE id = ?)`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM books WHERE id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// --- Download Queue ---

func (s *SQLiteDB) EnqueueDownload(ctx context.Context, item *DownloadQueue) error {
	queued, err := s.autoDownloadStore().enqueue(ctx, item, false)
	if err == nil && !queued {
		return ErrDownloadAlreadyQueued
	}
	return err
}

func (s *SQLiteDB) GetNextPendingDownload(ctx context.Context) (*DownloadQueue, error) {
	return s.GetNextPendingDownloadForAccounts(ctx, DownloadAccountFilter{PrimaryAvailable: true})
}

func (s *SQLiteDB) GetNextPendingDownloadForAccounts(ctx context.Context, filter DownloadAccountFilter) (*DownloadQueue, error) {
	// Atomically claim the next pending item by updating its status to active
	// in the same transaction, preventing duplicate processing by concurrent workers.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	query := `SELECT id, book_id, asin, priority, status, progress, error, started_at, completed_at, created_at, updated_at
		 FROM download_queue WHERE status IN (?, ?)
		   AND (status = ? OR NOT EXISTS (
		     SELECT 1 FROM books WHERE books.id = download_queue.book_id AND exclusion_hold_until > ?
		   ))`
	args := []interface{}{DownloadStatusPending, DownloadStatusReorganize, DownloadStatusReorganize, time.Now().Unix()}
	if !filter.PrimaryAvailable {
		if len(filter.Available) == 0 {
			query += ` AND status = ?`
			args = append(args, DownloadStatusReorganize)
		} else {
			query += ` AND (status = ? OR EXISTS (SELECT 1 FROM books WHERE books.id = download_queue.book_id AND account_id IN (` +
				strings.TrimRight(strings.Repeat("?,", len(filter.Available)), ",") + `)))`
			args = append(args, DownloadStatusReorganize)
			for _, id := range filter.Available {
				args = append(args, id)
			}
		}
	} else if len(filter.Paused) > 0 {
		query += ` AND (status = ? OR NOT EXISTS (SELECT 1 FROM books WHERE books.id = download_queue.book_id AND account_id IN (` +
			strings.TrimRight(strings.Repeat("?,", len(filter.Paused)), ",") + `)))`
		args = append(args, DownloadStatusReorganize)
		for _, id := range filter.Paused {
			args = append(args, id)
		}
	}
	query += ` ORDER BY priority DESC, created_at ASC LIMIT 1`
	row := tx.QueryRowContext(ctx, query, args...)

	var d DownloadQueue
	if err := row.Scan(&d.ID, &d.BookID, &d.ASIN, &d.Priority, &d.Status, &d.Progress,
		&d.Error, &d.StartedAt, &d.CompletedAt, &d.CreatedAt, &d.UpdatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("scan download: %w", err)
	}

	now := time.Now()
	claimStatus := DownloadStatusActive
	if d.Status == DownloadStatusReorganize {
		claimStatus = DownloadStatusReorganizing
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE download_queue SET status = ?, started_at = ?, updated_at = ? WHERE id = ?`,
		claimStatus, now, now, d.ID)
	if err != nil {
		return nil, fmt.Errorf("claim download: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit tx: %w", err)
	}

	d.Status = claimStatus
	d.StartedAt = &now
	return &d, nil
}

func (s *SQLiteDB) UpdateDownload(ctx context.Context, item *DownloadQueue) error {
	item.UpdatedAt = time.Now()
	_, err := s.db.ExecContext(ctx,
		`UPDATE download_queue SET status = ?, progress = ?, error = ?, started_at = ?, completed_at = ?, updated_at = ?
		 WHERE id = ?`,
		item.Status, item.Progress, item.Error, item.StartedAt, item.CompletedAt, item.UpdatedAt, item.ID)
	return err
}

func (s *SQLiteDB) ListDownloads(ctx context.Context, status *DownloadStatus) ([]DownloadQueue, error) {
	query := `SELECT id, book_id, asin, priority, status, progress, error, started_at, completed_at, created_at, updated_at
	          FROM download_queue`
	var args []interface{}
	if status != nil {
		query += " WHERE status = ?"
		args = append(args, *status)
	}
	query += " ORDER BY priority DESC, created_at ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list downloads: %w", err)
	}
	defer rows.Close()

	var items []DownloadQueue
	for rows.Next() {
		var d DownloadQueue
		if err := rows.Scan(&d.ID, &d.BookID, &d.ASIN, &d.Priority, &d.Status, &d.Progress,
			&d.Error, &d.StartedAt, &d.CompletedAt, &d.CreatedAt, &d.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan download: %w", err)
		}
		items = append(items, d)
	}
	return items, rows.Err()
}

func (s *SQLiteDB) CancelDownload(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE download_queue SET status = ?, updated_at = ? WHERE id = ? AND status = ?`,
		DownloadStatusCancelled, time.Now(), id, DownloadStatusPending)
	return err
}

func (s *SQLiteDB) RetryDownload(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("retry download: begin tx: %w", err)
	}
	defer tx.Rollback()

	// Look up the queue entry to get ASIN and book_id.
	var asin string
	var bookID int64
	var priority int
	err = tx.QueryRowContext(ctx,
		`SELECT asin, book_id, priority FROM download_queue WHERE id = ? AND status = ?`,
		id, DownloadStatusFailed).Scan(&asin, &bookID, &priority)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil // already retried or not found
		}
		return fmt.Errorf("retry download: lookup: %w", err)
	}

	now := time.Now()
	var newID int64
	err = tx.QueryRowContext(ctx,
		`INSERT INTO download_queue (book_id, asin, priority, status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (asin) WHERE status IN ('pending', 'active', 'reorganize', 'reorganizing') DO NOTHING
		 RETURNING id`,
		bookID, asin, priority, DownloadStatusPending, now, now).Scan(&newID)
	if err != nil {
		if err == sql.ErrNoRows {
			preserved, preserveErr := s.autoDownloadStore().preserveDeferredManual(ctx, tx, bookID, asin, priority)
			if preserveErr != nil {
				return fmt.Errorf("retry download: preserve manual override: %w", preserveErr)
			}
			if preserved {
				if err := tx.Commit(); err != nil {
					return fmt.Errorf("retry download: commit manual override: %w", err)
				}
			}
			return ErrDownloadAlreadyQueued
		}
		return fmt.Errorf("retry download: enqueue: %w", err)
	}

	// Preserve the failed rows unless the replacement was actually queued.
	_, err = tx.ExecContext(ctx,
		`UPDATE download_queue SET status = ?, updated_at = ? WHERE asin = ? AND status = ?`,
		DownloadStatusCancelled, now, asin, DownloadStatusFailed)
	if err != nil {
		return fmt.Errorf("retry download: cancel duplicates: %w", err)
	}

	// Reset book status to queued.
	_, err = tx.ExecContext(ctx,
		`UPDATE books SET status = ?, updated_at = ? WHERE id = ?`,
		BookStatusQueued, now, bookID)
	if err != nil {
		return fmt.Errorf("retry download: reset book: %w", err)
	}

	return tx.Commit()
}

func (s *SQLiteDB) RetryAllDownloads(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("retry all: begin tx: %w", err)
	}
	defer tx.Rollback()

	now := time.Now()

	// Collect one queue entry per unique ASIN from failed rows (for book_id + priority).
	rows, err := tx.QueryContext(ctx,
		`SELECT DISTINCT asin, book_id, MAX(priority) as priority
		 FROM download_queue WHERE status = ?
		 GROUP BY asin, book_id ORDER BY book_id, asin`,
		DownloadStatusFailed)
	if err != nil {
		return 0, fmt.Errorf("retry all: list failed: %w", err)
	}
	type entry struct {
		asin     string
		bookID   int64
		priority int
	}
	var entries []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.asin, &e.bookID, &e.priority); err != nil {
			rows.Close()
			return 0, fmt.Errorf("retry all: scan: %w", err)
		}
		entries = append(entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	var retried int64
	for _, e := range entries {
		var excluded bool
		var holdUntil int64
		if err := tx.QueryRowContext(ctx, `SELECT exclude_auto_download, exclusion_hold_until FROM books WHERE id = ?`, e.bookID).
			Scan(&excluded, &holdUntil); err != nil {
			return 0, fmt.Errorf("retry all: load book %d: %w", e.bookID, err)
		}
		if excluded || holdUntil > time.Now().Unix() {
			continue
		}
		result, err := tx.ExecContext(ctx,
			`INSERT INTO download_queue (book_id, asin, priority, status, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?)
			 ON CONFLICT (asin) WHERE status IN ('pending', 'active', 'reorganize', 'reorganizing') DO NOTHING`,
			e.bookID, e.asin, e.priority, DownloadStatusPending, now, now)
		if err != nil {
			return 0, fmt.Errorf("retry all: enqueue %s: %w", e.asin, err)
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("retry all: check enqueue %s: %w", e.asin, err)
		}
		if inserted == 0 {
			continue
		}
		retried++

		// Cancel all failed entries for this ASIN.
		if _, err := tx.ExecContext(ctx,
			`UPDATE download_queue SET status = ?, updated_at = ? WHERE asin = ? AND status = ?`,
			DownloadStatusCancelled, now, e.asin, DownloadStatusFailed); err != nil {
			return 0, fmt.Errorf("retry all: cancel %s: %w", e.asin, err)
		}
		// Reset book status.
		if _, err := tx.ExecContext(ctx,
			`UPDATE books SET status = ?, updated_at = ? WHERE id = ?`,
			BookStatusQueued, now, e.bookID); err != nil {
			return 0, fmt.Errorf("retry all: reset book %s: %w", e.asin, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return retried, nil
}

// --- Sync History ---

func (s *SQLiteDB) CreateSync(ctx context.Context, sync *SyncHistory) error {
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO sync_history (started_at, status) VALUES (?, ?)`,
		sync.StartedAt, sync.Status)
	if err != nil {
		return fmt.Errorf("create sync: %w", err)
	}
	sync.ID, _ = result.LastInsertId()
	return nil
}

func (s *SQLiteDB) UpdateSync(ctx context.Context, sync *SyncHistory) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE sync_history SET completed_at = ?, books_found = ?, books_added = ?, status = ?, error = ?
		 WHERE id = ?`,
		sync.CompletedAt, sync.BooksFound, sync.BooksAdded, sync.Status, sync.Error, sync.ID)
	return err
}

func (s *SQLiteDB) GetLastSync(ctx context.Context) (*SyncHistory, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, started_at, completed_at, books_found, books_added, status, error
		 FROM sync_history ORDER BY id DESC LIMIT 1`)
	var sh SyncHistory
	err := row.Scan(&sh.ID, &sh.StartedAt, &sh.CompletedAt, &sh.BooksFound, &sh.BooksAdded, &sh.Status, &sh.Error)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get last sync: %w", err)
	}
	return &sh, nil
}

// --- Settings ---

func (s *SQLiteDB) GetSetting(ctx context.Context, key string) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return value, err
}

func (s *SQLiteDB) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, time.Now())
	return err
}

// --- Devices ---

func (s *SQLiteDB) GetActiveDevice(ctx context.Context) (*Device, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, marketplace, credentials, is_active, created_at, updated_at
		 FROM devices WHERE is_active = 1 LIMIT 1`)
	return s.scanDevice(row)
}

func (s *SQLiteDB) SaveDevice(ctx context.Context, device *Device) error {
	now := time.Now()
	device.UpdatedAt = now
	if device.CreatedAt.IsZero() {
		device.CreatedAt = now
	}

	// Deactivate all if this one is active
	if device.IsActive {
		if _, err := s.db.ExecContext(ctx, `UPDATE devices SET is_active = 0`); err != nil {
			return fmt.Errorf("deactivate devices: %w", err)
		}
	}

	if device.ID == 0 {
		result, err := s.db.ExecContext(ctx,
			`INSERT INTO devices (name, marketplace, credentials, is_active, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			device.Name, device.Marketplace, device.Credentials, device.IsActive, device.CreatedAt, device.UpdatedAt)
		if err != nil {
			return fmt.Errorf("insert device: %w", err)
		}
		device.ID, _ = result.LastInsertId()
	} else {
		_, err := s.db.ExecContext(ctx,
			`UPDATE devices SET name = ?, marketplace = ?, credentials = ?, is_active = ?, updated_at = ?
			 WHERE id = ?`,
			device.Name, device.Marketplace, device.Credentials, device.IsActive, device.UpdatedAt, device.ID)
		if err != nil {
			return fmt.Errorf("update device: %w", err)
		}
	}
	return nil
}

func (s *SQLiteDB) ListDevices(ctx context.Context) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, marketplace, credentials, is_active, created_at, updated_at FROM devices`)
	if err != nil {
		return nil, fmt.Errorf("list devices: %w", err)
	}
	defer rows.Close()

	var devices []Device
	for rows.Next() {
		var d Device
		if err := rows.Scan(&d.ID, &d.Name, &d.Marketplace, &d.Credentials, &d.IsActive, &d.CreatedAt, &d.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan device: %w", err)
		}
		devices = append(devices, d)
	}
	return devices, rows.Err()
}

func (s *SQLiteDB) DeleteDevice(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM devices WHERE id = ?`, id)
	return err
}

// --- Audible accounts ---

const audibleAccountColumns = `id, display_name, marketplace, customer_id, credentials, enabled, created_at, updated_at`

func (s *SQLiteDB) CreateAudibleAccount(ctx context.Context, a *AudibleAccount) error {
	now := time.Now()
	a.UpdatedAt = now
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO audible_accounts (`+audibleAccountColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.DisplayName, a.Marketplace, a.CustomerID, a.Credentials, a.Enabled, a.CreatedAt, a.UpdatedAt)
	if err != nil {
		return fmt.Errorf("insert audible account: %w", err)
	}
	return nil
}

func (s *SQLiteDB) GetAudibleAccount(ctx context.Context, id string) (*AudibleAccount, error) {
	return s.scanAudibleAccount(s.db.QueryRowContext(ctx,
		`SELECT `+audibleAccountColumns+` FROM audible_accounts WHERE id = ?`, id))
}

func (s *SQLiteDB) GetAudibleAccountByCustomerID(ctx context.Context, customerID string) (*AudibleAccount, error) {
	if strings.TrimSpace(customerID) == "" {
		return nil, nil
	}
	return s.scanAudibleAccount(s.db.QueryRowContext(ctx,
		`SELECT `+audibleAccountColumns+` FROM audible_accounts WHERE customer_id = ? LIMIT 1`, customerID))
}

func (s *SQLiteDB) ListAudibleAccounts(ctx context.Context) ([]AudibleAccount, error) {
	return s.queryAudibleAccounts(ctx, `SELECT `+audibleAccountColumns+` FROM audible_accounts ORDER BY created_at`)
}

func (s *SQLiteDB) ListEnabledAudibleAccounts(ctx context.Context) ([]AudibleAccount, error) {
	return s.queryAudibleAccounts(ctx, `SELECT `+audibleAccountColumns+` FROM audible_accounts WHERE enabled = 1 ORDER BY created_at`)
}

func (s *SQLiteDB) UpdateAudibleAccount(ctx context.Context, a *AudibleAccount) error {
	a.UpdatedAt = time.Now()
	_, err := s.db.ExecContext(ctx,
		`UPDATE audible_accounts SET display_name = ?, marketplace = ?, customer_id = ?,
		    credentials = ?, enabled = ?, updated_at = ? WHERE id = ?`,
		a.DisplayName, a.Marketplace, a.CustomerID, a.Credentials, a.Enabled, a.UpdatedAt, a.ID)
	if err != nil {
		return fmt.Errorf("update audible account: %w", err)
	}
	return nil
}

func (s *SQLiteDB) DeleteAudibleAccount(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM audible_accounts WHERE id = ?`, id)
	return err
}

func (s *SQLiteDB) SetBookAccount(ctx context.Context, asin, accountID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE books SET account_id = ? WHERE asin = ?`, accountID, asin)
	return err
}

func (s *SQLiteDB) GetBookAccount(ctx context.Context, asin string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT account_id FROM books WHERE asin = ?`, asin).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return id, err
}

func (s *SQLiteDB) ReplaceBookAccounts(ctx context.Context, asin string, accountIDs []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM book_audible_accounts WHERE asin = ?`, asin); err != nil {
		return fmt.Errorf("clear book accounts: %w", err)
	}
	for _, id := range accountIDs {
		if id == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO book_audible_accounts (asin, account_id) VALUES (?, ?) ON CONFLICT DO NOTHING`,
			asin, id); err != nil {
			return fmt.Errorf("insert book account: %w", err)
		}
	}
	return tx.Commit()
}

func (s *SQLiteDB) ListASINsForAccount(ctx context.Context, accountID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT asin FROM book_audible_accounts WHERE account_id = ? ORDER BY asin`, accountID)
	if err != nil {
		return nil, fmt.Errorf("list asins for account: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *SQLiteDB) GetBookAccountsForASINs(ctx context.Context, asins []string) (map[string][]string, error) {
	out := make(map[string][]string, len(asins))
	if len(asins) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(asins))
	args := make([]interface{}, len(asins))
	for i, a := range asins {
		placeholders[i] = "?"
		args[i] = a
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT asin, account_id FROM book_audible_accounts WHERE asin IN (`+strings.Join(placeholders, ",")+`) ORDER BY account_id`,
		args...)
	if err != nil {
		return nil, fmt.Errorf("get book accounts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var asin, id string
		if err := rows.Scan(&asin, &id); err != nil {
			return nil, err
		}
		out[asin] = append(out[asin], id)
	}
	return out, rows.Err()
}

func (s *SQLiteDB) queryAudibleAccounts(ctx context.Context, query string, args ...any) ([]AudibleAccount, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list audible accounts: %w", err)
	}
	defer rows.Close()
	var out []AudibleAccount
	for rows.Next() {
		var a AudibleAccount
		if err := rows.Scan(&a.ID, &a.DisplayName, &a.Marketplace, &a.CustomerID,
			&a.Credentials, &a.Enabled, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan audible account: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *SQLiteDB) scanAudibleAccount(row *sql.Row) (*AudibleAccount, error) {
	var a AudibleAccount
	err := row.Scan(&a.ID, &a.DisplayName, &a.Marketplace, &a.CustomerID,
		&a.Credentials, &a.Enabled, &a.CreatedAt, &a.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan audible account: %w", err)
	}
	return &a, nil
}

// --- Helpers ---

func (s *SQLiteDB) scanBook(row *sql.Row) (*Book, error) {
	var b Book
	err := row.Scan(&b.ID, &b.ASIN, &b.Title, &b.Author, &b.AuthorASIN, &b.Narrator,
		&b.Publisher, &b.Description, &b.Duration, &b.Series, &b.SeriesPosition,
		&b.CoverURL, &b.PurchaseDate, &b.ReleaseDate, &b.DRMType, &b.Status,
		&b.UnavailableReason, &b.FilePath, &b.FileSize, &b.ExcludeAutoDownload,
		&b.AutoQueueDiscoveryPending, &b.CreatedAt, &b.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan book: %w", err)
	}
	return &b, nil
}

func (s *SQLiteDB) scanBookRow(rows *sql.Rows) (*Book, error) {
	var b Book
	err := rows.Scan(&b.ID, &b.ASIN, &b.Title, &b.Author, &b.AuthorASIN, &b.Narrator,
		&b.Publisher, &b.Description, &b.Duration, &b.Series, &b.SeriesPosition,
		&b.CoverURL, &b.PurchaseDate, &b.ReleaseDate, &b.DRMType, &b.Status,
		&b.UnavailableReason, &b.FilePath, &b.FileSize, &b.ExcludeAutoDownload,
		&b.AutoQueueDiscoveryPending, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("scan book row: %w", err)
	}
	return &b, nil
}

func (s *SQLiteDB) scanDownload(row *sql.Row) (*DownloadQueue, error) {
	var d DownloadQueue
	err := row.Scan(&d.ID, &d.BookID, &d.ASIN, &d.Priority, &d.Status, &d.Progress,
		&d.Error, &d.StartedAt, &d.CompletedAt, &d.CreatedAt, &d.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan download: %w", err)
	}
	return &d, nil
}

func (s *SQLiteDB) scanDevice(row *sql.Row) (*Device, error) {
	var d Device
	err := row.Scan(&d.ID, &d.Name, &d.Marketplace, &d.Credentials, &d.IsActive, &d.CreatedAt, &d.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan device: %w", err)
	}
	return &d, nil
}

var allowedSortColumns = map[string]string{
	"title":         "title",
	"author":        "author",
	"purchase_date": "purchase_date",
	"status":        "status",
	"created_at":    "created_at",
	"duration":      "duration",
}

func sanitizeSortColumn(col string) string {
	if mapped, ok := allowedSortColumns[col]; ok {
		return mapped
	}
	return "purchase_date"
}

func buildBookWhere(filter BookFilter) (string, []interface{}) {
	var clauses []string
	var args []interface{}

	if filter.ExcludeAutoDownload != nil {
		clauses = append(clauses, "exclude_auto_download = ?")
		args = append(args, *filter.ExcludeAutoDownload)
	}
	if filter.AutoQueueDiscoveryPending != nil {
		clauses = append(clauses, "auto_queue_discovery_pending = ?")
		args = append(args, *filter.AutoQueueDiscoveryPending)
	}
	if filter.Status != nil {
		clauses = append(clauses, "status = ?")
		args = append(args, *filter.Status)
	}
	if len(filter.ExcludeStatuses) > 0 {
		placeholders := make([]string, 0, len(filter.ExcludeStatuses))
		for range filter.ExcludeStatuses {
			placeholders = append(placeholders, "?")
		}
		clauses = append(clauses, "status NOT IN ("+strings.Join(placeholders, ",")+")")
		for _, status := range filter.ExcludeStatuses {
			args = append(args, status)
		}
	}
	if filter.Search != "" {
		clauses = append(clauses, "(title LIKE ? OR author LIKE ? OR series LIKE ? OR asin LIKE ?)")
		search := "%" + filter.Search + "%"
		args = append(args, search, search, search, search)
	}
	if filter.OnDisk != nil {
		if *filter.OnDisk {
			clauses = append(clauses, "file_path != ''")
		} else {
			clauses = append(clauses, "(file_path IS NULL OR file_path = '')")
		}
	}
	// "Present in destination" — there is a synced/syncing row for
	// this (book, destination). The index on (destination_id, sync_state)
	// keeps the subquery cheap.
	for _, destID := range filter.PresentInDestinations {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM book_library_destinations bld WHERE bld.book_id = books.id AND bld.destination_id = ? AND bld.sync_state IN ('synced','syncing'))")
		args = append(args, destID)
	}
	for _, destID := range filter.MissingFromDestinations {
		clauses = append(clauses, "NOT EXISTS (SELECT 1 FROM book_library_destinations bld WHERE bld.book_id = books.id AND bld.destination_id = ? AND bld.sync_state IN ('synced','syncing'))")
		args = append(args, destID)
	}
	if filter.AccountID != "" {
		// books.account_id is the legacy single-owner fallback for rows
		// synced before the junction existed.
		clauses = append(clauses, "(EXISTS (SELECT 1 FROM book_audible_accounts baa WHERE baa.asin = books.asin AND baa.account_id = ?) OR books.account_id = ?)")
		args = append(args, filter.AccountID, filter.AccountID)
	}

	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// --- Users ---

const userColumns = `id, username, password, salt, iterations, identifier,
	oidc_subject, oidc_issuer, auth_source, created_at, updated_at`

func (s *SQLiteDB) scanUser(row *sql.Row) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Username, &u.Password, &u.Salt, &u.Iterations,
		&u.Identifier, &u.OIDCSubject, &u.OIDCIssuer, &u.AuthSource,
		&u.CreatedAt, &u.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *SQLiteDB) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	return s.scanUser(s.db.QueryRowContext(ctx,
		`SELECT `+userColumns+`
		 FROM users WHERE username = ? COLLATE NOCASE LIMIT 1`, username))
}

func (s *SQLiteDB) GetUserByID(ctx context.Context, id int64) (*User, error) {
	return s.scanUser(s.db.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users WHERE id = ?`, id))
}

func (s *SQLiteDB) GetFirstUser(ctx context.Context) (*User, error) {
	return s.scanUser(s.db.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users ORDER BY id ASC LIMIT 1`))
}

func (s *SQLiteDB) GetUserByOIDC(ctx context.Context, issuer, subject string) (*User, error) {
	if subject == "" {
		return nil, nil
	}
	return s.scanUser(s.db.QueryRowContext(ctx,
		`SELECT `+userColumns+`
		 FROM users WHERE oidc_issuer = ? AND oidc_subject = ? AND oidc_subject <> '' LIMIT 1`,
		issuer, subject))
}

func (s *SQLiteDB) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func (s *SQLiteDB) UpsertUser(ctx context.Context, user *User) error {
	now := time.Now()
	user.UpdatedAt = now
	if user.CreatedAt.IsZero() {
		user.CreatedAt = now
	}
	if user.AuthSource == "" {
		user.AuthSource = "forms"
	}
	if user.ID == 0 {
		res, err := s.db.ExecContext(ctx,
			`INSERT INTO users (username, password, salt, iterations, identifier,
			                    oidc_subject, oidc_issuer, auth_source, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			user.Username, user.Password, user.Salt, user.Iterations, user.Identifier,
			user.OIDCSubject, user.OIDCIssuer, user.AuthSource,
			user.CreatedAt, user.UpdatedAt)
		if err != nil {
			if isSQLiteUniqueErr(err) {
				return ErrDuplicateUser
			}
			return fmt.Errorf("insert user: %w", err)
		}
		user.ID, _ = res.LastInsertId()
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET username = ?, password = ?, salt = ?, iterations = ?,
		                  identifier = ?, oidc_subject = ?, oidc_issuer = ?,
		                  auth_source = ?, updated_at = ?
		 WHERE id = ?`,
		user.Username, user.Password, user.Salt, user.Iterations, user.Identifier,
		user.OIDCSubject, user.OIDCIssuer, user.AuthSource,
		user.UpdatedAt, user.ID)
	if err != nil {
		if isSQLiteUniqueErr(err) {
			return ErrDuplicateUser
		}
		return fmt.Errorf("update user: %w", err)
	}
	return nil
}

// isSQLiteUniqueErr reports whether err is the SQLite "UNIQUE constraint
// failed" error. We match on the string because the modernc.org/sqlite driver
// (the only one we use) doesn't expose a typed constraint error and pulling
// in a vendor-specific dependency just for this is overkill.
func isSQLiteUniqueErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func (s *SQLiteDB) RotateUserIdentifier(ctx context.Context, userID int64, newIdentifier string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET identifier = ?, updated_at = ? WHERE id = ?`,
		newIdentifier, time.Now(), userID)
	return err
}

func (s *SQLiteDB) DeleteUser(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	return err
}

// --- Sessions ---

func (s *SQLiteDB) CreateSession(ctx context.Context, sess *Session) error {
	now := time.Now()
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.LastSeen.IsZero() {
		sess.LastSeen = now
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (token, user_id, identifier, expires_at, last_seen, created_at, user_agent, ip)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.Token, sess.UserID, sess.Identifier, sess.ExpiresAt, sess.LastSeen,
		sess.CreatedAt, sess.UserAgent, sess.IP)
	if err != nil {
		return fmt.Errorf("insert session: %w", err)
	}
	return nil
}

func (s *SQLiteDB) GetSession(ctx context.Context, token string) (*Session, error) {
	var sess Session
	err := s.db.QueryRowContext(ctx,
		`SELECT token, user_id, identifier, expires_at, last_seen, created_at, user_agent, ip
		 FROM sessions WHERE token = ?`, token).Scan(
		&sess.Token, &sess.UserID, &sess.Identifier, &sess.ExpiresAt, &sess.LastSeen,
		&sess.CreatedAt, &sess.UserAgent, &sess.IP)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sess, nil
}

func (s *SQLiteDB) TouchSession(ctx context.Context, token string, lastSeen time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET last_seen = ? WHERE token = ?`, lastSeen, token)
	return err
}

func (s *SQLiteDB) DeleteSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token = ?`, token)
	return err
}

func (s *SQLiteDB) DeleteSessionsForUser(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

func (s *SQLiteDB) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
