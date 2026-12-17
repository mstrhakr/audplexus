package database

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestPostgresDownloadClaimsSkipPausedAccounts(t *testing.T) {
	dsn := os.Getenv("AUDPLEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AUDPLEXUS_TEST_POSTGRES_DSN is not set")
	}
	db, err := NewPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	testDownloadClaimsSkipPausedAccounts(t, db)
}

func TestPostgresRateLimitedRequeuePreservesConcurrentBookState(t *testing.T) {
	dsn := os.Getenv("AUDPLEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AUDPLEXUS_TEST_POSTGRES_DSN is not set")
	}
	db, err := NewPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	testRateLimitedRequeuePreservesConcurrentBookState(t, db)
}

func TestPostgresReconcileBookFilePreservesConcurrentState(t *testing.T) {
	dsn := os.Getenv("AUDPLEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AUDPLEXUS_TEST_POSTGRES_DSN is not set")
	}
	db, err := NewPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	testReconcileBookFilePreservesConcurrentState(t, db)
}

func TestPostgresExclusionHoldAndQueue(t *testing.T) {
	dsn := os.Getenv("AUDPLEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AUDPLEXUS_TEST_POSTGRES_DSN is not set")
	}

	db, err := NewPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	book := &Book{ASIN: "EXCLUSION_PG_TEST", Title: "Postgres test", Status: BookStatusNew}
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteBook(context.Background(), book.ID) })
	item := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}
	queued, err := db.EnqueueAutomaticDownload(ctx, item)
	if err != nil || !queued {
		t.Fatalf("automatic enqueue = %v, %v", queued, err)
	}
	preview, err := db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "pg-hold", time.Now().Add(time.Minute))
	if err != nil || preview.Waiting != 1 {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	if claimed, err := db.GetNextPendingDownload(ctx); err != nil || claimed != nil {
		t.Fatalf("held claim = %+v, %v", claimed, err)
	}
	removed, err := db.FinishDownloadExclusion(ctx, "pg-hold", true, true)
	if err != nil || removed != 1 {
		t.Fatalf("finish = %d, %v", removed, err)
	}
	got, err := db.GetBook(ctx, book.ID)
	if err != nil || !got.ExcludeAutoDownload || got.Status != BookStatusNew {
		t.Fatalf("book = %+v, %v", got, err)
	}
	queued, err = db.EnqueueAutomaticDownload(ctx, item)
	if err != nil || queued {
		t.Fatalf("excluded enqueue = %v, %v", queued, err)
	}
}

func TestPostgresExclusionClaimRace(t *testing.T) {
	dsn := os.Getenv("AUDPLEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AUDPLEXUS_TEST_POSTGRES_DSN is not set")
	}
	db, err := NewPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	testExclusionClaimRace(t, db)
}

func TestPostgresExclusionEnqueueRace(t *testing.T) {
	dsn := os.Getenv("AUDPLEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AUDPLEXUS_TEST_POSTGRES_DSN is not set")
	}
	db, err := NewPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	testExclusionEnqueueRace(t, db)
}

func TestPostgresExclusionManualEnqueueRace(t *testing.T) {
	dsn := os.Getenv("AUDPLEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AUDPLEXUS_TEST_POSTGRES_DSN is not set")
	}
	db, err := NewPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	testExclusionManualEnqueueRace(t, db)
}

func TestPostgresExclusionReviewQueueBehavior(t *testing.T) {
	dsn := os.Getenv("AUDPLEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AUDPLEXUS_TEST_POSTGRES_DSN is not set")
	}
	db, err := NewPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	testExclusionReviewQueueBehavior(t, db)
}

func TestPostgresSyncUpsertPreservesConcurrentQueueChanges(t *testing.T) {
	dsn := os.Getenv("AUDPLEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AUDPLEXUS_TEST_POSTGRES_DSN is not set")
	}
	db, err := NewPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	testSyncUpsertPreservesConcurrentQueueChanges(t, db)
}

func TestPostgresDeferredAutomaticDownloads(t *testing.T) {
	dsn := os.Getenv("AUDPLEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AUDPLEXUS_TEST_POSTGRES_DSN is not set")
	}
	db, err := NewPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	testDeferredAutomaticDownloads(t, db)
}

func TestPostgresRetryLocksBookBeforeEnqueue(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		name := "single"
		if bulk {
			name = "bulk"
		}
		t.Run(name, func(t *testing.T) { testPostgresRetryLocksBookBeforeEnqueue(t, bulk) })
	}
}

func testPostgresRetryLocksBookBeforeEnqueue(t *testing.T, bulk bool) {
	t.Helper()
	dsn := os.Getenv("AUDPLEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AUDPLEXUS_TEST_POSTGRES_DSN is not set")
	}
	db, err := NewPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	book := &Book{ASIN: "REVIEW_LOCK_ORDER", Title: "Retry lock order", Status: BookStatusNew}
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteBook(context.Background(), book.ID) })
	failed := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN, Status: DownloadStatusFailed}
	if err := db.EnqueueDownload(ctx, failed); err != nil {
		t.Fatal(err)
	}

	tx, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM books WHERE id = $1 FOR UPDATE`, book.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	type result struct {
		count int64
		err   error
	}
	retryResult := make(chan result, 1)
	go func() {
		if bulk {
			count, err := db.RetryAllDownloads(ctx)
			retryResult <- result{count: count, err: err}
		} else {
			retryResult <- result{err: db.RetryDownload(ctx, failed.ID)}
		}
	}()
	for {
		var waiting bool
		err := db.db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			  AND query LIKE '%books%' AND pid <> pg_backend_pid())`).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("retry did not wait for the book lock")
		case <-time.After(20 * time.Millisecond):
		}
	}
	now := time.Now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO download_queue
		(book_id, asin, priority, status, created_at, updated_at) VALUES ($1, $2, 0, $3, $4, $4)`,
		book.ID, book.ASIN, DownloadStatusPending, now); err != nil {
		t.Fatalf("manual enqueue while holding book lock: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	outcome := <-retryResult
	if bulk && (outcome.err != nil || outcome.count != 0) {
		t.Fatalf("bulk retry after manual enqueue = %d, %v", outcome.count, outcome.err)
	}
	if !bulk && !errors.Is(outcome.err, ErrDownloadAlreadyQueued) {
		t.Fatalf("retry after manual enqueue = %v", outcome.err)
	}
}
