package database

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

func createQueueTestBook(t *testing.T, db *SQLiteDB, asin string) *Book {
	t.Helper()
	book := &Book{
		ASIN:   asin,
		Title:  "Queue test book",
		Author: "Queue test author",
		Status: BookStatusNew,
	}
	if err := db.UpsertBook(context.Background(), book); err != nil {
		t.Fatalf("UpsertBook: %v", err)
	}
	return book
}

func TestDownloadClaimsSkipPausedAccounts(t *testing.T) {
	testDownloadClaimsSkipPausedAccounts(t, newTestSQLite(t))
}

func TestRateLimitedRequeuePreservesConcurrentBookState(t *testing.T) {
	testRateLimitedRequeuePreservesConcurrentBookState(t, newTestSQLite(t))
}

func testRateLimitedRequeuePreservesConcurrentBookState(t *testing.T, db Database) {
	t.Helper()
	ctx := context.Background()
	book := &Book{ASIN: "COOLDOWN_REQUEUE", Title: "Rate-limited book", Status: BookStatusNew}
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.DeleteBook(context.Background(), book.ID); err != nil {
			t.Errorf("delete test book: %v", err)
		}
	})
	item := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}
	if err := db.EnqueueDownload(ctx, item); err != nil {
		t.Fatal(err)
	}
	claimed, err := db.GetNextPendingDownload(ctx)
	if err != nil || claimed == nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if err := db.RequeueRateLimitedDownload(ctx, claimed, "cooldown"); err != nil {
		t.Fatal(err)
	}
	pending := DownloadStatusPending
	rows, err := db.ListDownloads(ctx, &pending)
	if err != nil || len(rows) != 1 || rows[0].Error != "cooldown" || rows[0].StartedAt != nil {
		t.Fatalf("requeued rows = %+v, %v", rows, err)
	}
	claimed, err = db.GetNextPendingDownload(ctx)
	if err != nil || claimed == nil {
		t.Fatalf("second claim = %+v, %v", claimed, err)
	}
	if err := db.UpdateBookStatus(ctx, book.ID, BookStatusComplete); err != nil {
		t.Fatal(err)
	}
	if err := db.RequeueRateLimitedDownload(ctx, claimed, "cooldown"); err == nil {
		t.Fatal("expected concurrent book-state conflict")
	}
	active := DownloadStatusActive
	rows, err = db.ListDownloads(ctx, &active)
	if err != nil || len(rows) != 1 {
		t.Fatalf("active rows after conflict = %+v, %v", rows, err)
	}
	got, err := db.GetBook(ctx, book.ID)
	if err != nil || got.Status != BookStatusComplete {
		t.Fatalf("book after conflict = %+v, %v", got, err)
	}
}

func testDownloadClaimsSkipPausedAccounts(t *testing.T, db Database) {
	t.Helper()
	ctx := context.Background()
	for _, entry := range []struct {
		asin, account string
		status        DownloadStatus
		priority      int
	}{
		{"COOLDOWN_PAUSED", "account-a", DownloadStatusPending, 40},
		{"COOLDOWN_OTHER", "account-b", DownloadStatusPending, 30},
		{"COOLDOWN_LEGACY", "", DownloadStatusPending, 20},
		{"COOLDOWN_REORG", "account-a", DownloadStatusReorganize, 10},
	} {
		book := &Book{ASIN: entry.asin, Title: entry.asin, Status: BookStatusNew}
		if err := db.UpsertBook(ctx, book); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.DeleteBook(context.Background(), book.ID); err != nil {
				t.Errorf("delete test book: %v", err)
			}
		})
		if err := db.SetBookAccount(ctx, entry.asin, entry.account); err != nil {
			t.Fatal(err)
		}
		if err := db.EnqueueDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: entry.asin, Priority: entry.priority, Status: entry.status}); err != nil {
			t.Fatal(err)
		}
	}

	primaryPaused := DownloadAccountFilter{Available: []string{"account-b"}, Paused: []string{"account-a"}}
	for _, want := range []string{"COOLDOWN_OTHER", "COOLDOWN_REORG", ""} {
		item, err := db.GetNextPendingDownloadForAccounts(ctx, primaryPaused)
		if err != nil {
			t.Fatal(err)
		}
		if (item == nil) != (want == "") || (item != nil && item.ASIN != want) {
			t.Fatalf("claim = %+v, want %q", item, want)
		}
	}
	primaryAvailable := DownloadAccountFilter{PrimaryAvailable: true, Paused: []string{"account-a"}}
	item, err := db.GetNextPendingDownloadForAccounts(ctx, primaryAvailable)
	if err != nil || item == nil || item.ASIN != "COOLDOWN_LEGACY" {
		t.Fatalf("legacy claim = %+v, %v", item, err)
	}
	item, err = db.GetNextPendingDownloadForAccounts(ctx, DownloadAccountFilter{PrimaryAvailable: true})
	if err != nil || item == nil || item.ASIN != "COOLDOWN_PAUSED" {
		t.Fatalf("resumed claim = %+v, %v", item, err)
	}
}

func TestEnqueueDownloadAllowsOnlyOneLiveItemPerASIN(t *testing.T) {
	db := newTestSQLite(t)
	ctx := context.Background()
	book := createQueueTestBook(t, db, "B0QUEUEONE")

	item := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN, Status: DownloadStatusPending}
	if err := db.EnqueueDownload(ctx, item); err != nil {
		t.Fatalf("EnqueueDownload: %v", err)
	}

	duplicate := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN, Status: DownloadStatusReorganize}
	if err := db.EnqueueDownload(ctx, duplicate); !errors.Is(err, ErrDownloadAlreadyQueued) {
		t.Fatalf("duplicate enqueue error = %v, want ErrDownloadAlreadyQueued", err)
	}

	claimed, err := db.GetNextPendingDownload(ctx)
	if err != nil || claimed == nil || claimed.Status != DownloadStatusActive {
		t.Fatalf("GetNextPendingDownload = (%+v, %v), want active item", claimed, err)
	}
	duplicate.Status = DownloadStatusPending
	if err := db.EnqueueDownload(ctx, duplicate); !errors.Is(err, ErrDownloadAlreadyQueued) {
		t.Fatalf("enqueue while active error = %v, want ErrDownloadAlreadyQueued", err)
	}

	claimed.Status = DownloadStatusFailed
	if err := db.UpdateDownload(ctx, claimed); err != nil {
		t.Fatalf("UpdateDownload failed status: %v", err)
	}
	if err := db.EnqueueDownload(ctx, duplicate); err != nil {
		t.Fatalf("enqueue after terminal status: %v", err)
	}
}

func TestEnqueueDownloadPreventsDuplicateReorganizationJobs(t *testing.T) {
	db := newTestSQLite(t)
	ctx := context.Background()
	book := createQueueTestBook(t, db, "B0QUEUEREORGANIZE")

	for _, status := range []DownloadStatus{DownloadStatusReorganize, DownloadStatusReorganizing} {
		item := &DownloadQueue{BookID: book.ID, ASIN: string(status), Status: status}
		if err := db.EnqueueDownload(ctx, item); err != nil {
			t.Fatalf("EnqueueDownload %s: %v", status, err)
		}
		duplicate := &DownloadQueue{BookID: book.ID, ASIN: string(status), Status: DownloadStatusPending}
		if err := db.EnqueueDownload(ctx, duplicate); !errors.Is(err, ErrDownloadAlreadyQueued) {
			t.Errorf("enqueue beside %s item error = %v, want ErrDownloadAlreadyQueued", status, err)
		}
	}
}

func TestConcurrentEnqueueDownloadCreatesOneLiveItemPerASIN(t *testing.T) {
	db := newTestSQLite(t)
	ctx := context.Background()
	book := createQueueTestBook(t, db, "B0QUEUECONCURRENT")

	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			results <- db.EnqueueDownload(ctx, &DownloadQueue{
				BookID: book.ID,
				ASIN:   book.ASIN,
				Status: DownloadStatusPending,
			})
		}()
	}
	close(start)
	workers.Wait()
	close(results)

	inserted, rejected := 0, 0
	for err := range results {
		switch {
		case err == nil:
			inserted++
		case errors.Is(err, ErrDownloadAlreadyQueued):
			rejected++
		default:
			t.Fatalf("EnqueueDownload: %v", err)
		}
	}
	if inserted != 1 || rejected != 1 {
		t.Fatalf("got %d inserted and %d rejected, want one of each", inserted, rejected)
	}
}

func TestRetryDownloadDoesNotDuplicateLiveASIN(t *testing.T) {
	db := newTestSQLite(t)
	ctx := context.Background()
	book := createQueueTestBook(t, db, "B0QUEUERETRY")

	failed := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN, Status: DownloadStatusFailed}
	if err := db.EnqueueDownload(ctx, failed); err != nil {
		t.Fatalf("EnqueueDownload failed item: %v", err)
	}
	active := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN, Status: DownloadStatusPending}
	if err := db.EnqueueDownload(ctx, active); err != nil {
		t.Fatalf("EnqueueDownload active item: %v", err)
	}
	claimed, err := db.GetNextPendingDownload(ctx)
	if err != nil || claimed == nil {
		t.Fatalf("GetNextPendingDownload = (%+v, %v)", claimed, err)
	}

	if err := db.RetryDownload(ctx, failed.ID); !errors.Is(err, ErrDownloadAlreadyQueued) {
		t.Fatalf("RetryDownload error = %v, want ErrDownloadAlreadyQueued", err)
	}
	rows, err := db.ListDownloads(ctx, nil)
	if err != nil {
		t.Fatalf("ListDownloads: %v", err)
	}
	statuses := map[DownloadStatus]int{}
	for _, row := range rows {
		statuses[row.Status]++
	}
	if statuses[DownloadStatusFailed] != 1 || statuses[DownloadStatusActive] != 1 || len(rows) != 2 {
		t.Fatalf("RetryDownload changed queue rows unexpectedly: %+v", rows)
	}
}

func TestRetryAllSkipsASINWithLiveQueueItem(t *testing.T) {
	db := newTestSQLite(t)
	ctx := context.Background()
	book := createQueueTestBook(t, db, "B0QUEUEALL")

	failed := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN, Status: DownloadStatusFailed}
	if err := db.EnqueueDownload(ctx, failed); err != nil {
		t.Fatalf("EnqueueDownload failed item: %v", err)
	}
	live := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN, Status: DownloadStatusPending}
	if err := db.EnqueueDownload(ctx, live); err != nil {
		t.Fatalf("EnqueueDownload live item: %v", err)
	}

	retried, err := db.RetryAllDownloads(ctx)
	if err != nil {
		t.Fatalf("RetryAllDownloads: %v", err)
	}
	if retried != 0 {
		t.Fatalf("RetryAllDownloads retried %d items, want 0", retried)
	}
	rows, err := db.ListDownloads(ctx, nil)
	if err != nil {
		t.Fatalf("ListDownloads: %v", err)
	}
	statuses := map[DownloadStatus]int{}
	for _, row := range rows {
		statuses[row.Status]++
	}
	if len(rows) != 2 || statuses[DownloadStatusFailed] != 1 || statuses[DownloadStatusPending] != 1 {
		t.Fatalf("RetryAllDownloads changed queue rows unexpectedly: %+v", rows)
	}
}

func TestLiveDownloadMigrationCancelsLegacyDuplicates(t *testing.T) {
	db := newTestSQLite(t)
	ctx := context.Background()
	book := createQueueTestBook(t, db, "B0QUEUEMIGRATION")

	if _, err := db.db.ExecContext(ctx, `DROP INDEX idx_download_queue_live_asin`); err != nil {
		t.Fatalf("drop live index: %v", err)
	}
	for range 2 {
		if _, err := db.db.ExecContext(ctx,
			`INSERT INTO download_queue (book_id, asin, status) VALUES (?, ?, ?)`,
			book.ID, book.ASIN, DownloadStatusPending); err != nil {
			t.Fatalf("insert legacy duplicate: %v", err)
		}
	}

	migration, err := migrations.ReadFile("migrations/013_unique_live_download_asin.up.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	for _, statement := range strings.Split(string(migration), ";") {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if _, err := db.db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("apply migration statement: %v", err)
		}
	}

	rows, err := db.ListDownloads(ctx, nil)
	if err != nil {
		t.Fatalf("ListDownloads: %v", err)
	}
	live, cancelled := 0, 0
	for _, row := range rows {
		switch row.Status {
		case DownloadStatusPending, DownloadStatusActive, DownloadStatusReorganize, DownloadStatusReorganizing:
			live++
		case DownloadStatusCancelled:
			cancelled++
		}
	}
	if live != 1 || cancelled != 1 {
		t.Fatalf("migration left %d live and %d cancelled items, want one each: %+v", live, cancelled, rows)
	}
}
