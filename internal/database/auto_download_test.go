package database

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestExclusionPersistsAndOnlyBlocksAutomaticQueueing(t *testing.T) {
	db := newTestSQLite(t)
	ctx := context.Background()
	book := createQueueTestBook(t, db, "B0EXCLUDE")
	if _, err := db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "hold", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "hold", true, false); err != nil {
		t.Fatal(err)
	}
	book.Title = "Updated by sync"
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	book, err := db.GetBook(ctx, book.ID)
	if err != nil || !book.ExcludeAutoDownload {
		t.Fatalf("exclusion after metadata upsert = %+v, %v", book, err)
	}
	excluded := false
	books, total, err := db.ListBooks(ctx, BookFilter{ExcludeAutoDownload: &excluded, Limit: 1})
	if err != nil || total != 0 || len(books) != 0 {
		t.Fatalf("eligible books = %v, %d, %v", books, total, err)
	}
	item := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}
	if queued, err := db.EnqueueAutomaticDownload(ctx, item); err != nil || queued {
		t.Fatalf("automatic enqueue = %v, %v", queued, err)
	}
	if err := db.EnqueueDownload(ctx, item); err != nil {
		t.Fatalf("manual enqueue: %v", err)
	}
	if _, err := db.RestoreAutomaticDownloads(ctx, []int64{book.ID}); err != nil {
		t.Fatal(err)
	}
	book, err = db.GetBook(ctx, book.ID)
	if err != nil || book.ExcludeAutoDownload {
		t.Fatalf("restored book = %+v, %v", book, err)
	}
}

func TestSyncDiscoveryPendingSurvivesUpdatesAndClearsOnAcceptedQueue(t *testing.T) {
	db := newTestSQLite(t)
	ctx := context.Background()
	book := &Book{
		ASIN: "DISCOVERY_PENDING", Title: "Discovery", Status: BookStatusNew,
		AutoQueueDiscoveryPending: true,
	}
	if err := db.UpsertBookFromSync(ctx, book, nil); err != nil {
		t.Fatal(err)
	}

	book.AutoQueueDiscoveryPending = false
	observed := BookStatusNew
	if err := db.UpsertBookFromSync(ctx, book, &observed); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetBook(ctx, book.ID)
	if err != nil || got == nil || !got.AutoQueueDiscoveryPending {
		t.Fatalf("discovery marker after sync update = %+v, %v", got, err)
	}

	item := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}
	queued, err := db.EnqueueAutomaticDownload(ctx, item)
	if err != nil || !queued {
		t.Fatalf("automatic enqueue = %v, %v", queued, err)
	}
	got, err = db.GetBook(ctx, book.ID)
	if err != nil || got == nil || got.AutoQueueDiscoveryPending || got.Status != BookStatusQueued {
		t.Fatalf("book after accepted queue = %+v, %v", got, err)
	}

	if _, err := db.db.ExecContext(ctx, `UPDATE books SET status = ?, auto_queue_discovery_pending = TRUE WHERE id = ?`, BookStatusNew, book.ID); err != nil {
		t.Fatal(err)
	}
	duplicate := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}
	queued, err = db.EnqueueAutomaticDownload(ctx, duplicate)
	if err != nil || queued {
		t.Fatalf("duplicate automatic enqueue = %v, %v; want no new job", queued, err)
	}
	got, err = db.GetBook(ctx, book.ID)
	if err != nil || got == nil || got.AutoQueueDiscoveryPending {
		t.Fatalf("discovery marker after duplicate accepted job = %+v, %v", got, err)
	}
	items, err := db.ListDownloads(ctx, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("download jobs = %d, %v; want one", len(items), err)
	}
}

func TestExclusionHoldKeepsWaitingJobsFromBeingClaimed(t *testing.T) {
	db := newTestSQLite(t)
	ctx := context.Background()
	waiting := createQueueTestBook(t, db, "B0WAITING")
	active := createQueueTestBook(t, db, "B0ACTIVE")
	other := createQueueTestBook(t, db, "B0OTHER")
	for _, book := range []*Book{active, waiting, other} {
		if err := db.EnqueueDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateBookStatus(ctx, book.ID, BookStatusQueued); err != nil {
			t.Fatal(err)
		}
	}
	claimed, err := db.GetNextPendingDownload(ctx)
	if err != nil || claimed == nil || claimed.BookID != active.ID {
		t.Fatalf("first claim = %+v, %v", claimed, err)
	}
	preview, err := db.PrepareDownloadExclusion(ctx, []int64{waiting.ID, active.ID}, "hold", time.Now().Add(time.Minute))
	if err != nil || preview.Selected != 2 || preview.Waiting != 1 || len(preview.Active) != 1 {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	if len(preview.ActiveBookIDs) != 1 || preview.ActiveBookIDs[0] != active.ID {
		t.Fatalf("active preview book IDs = %v, want %d", preview.ActiveBookIDs, active.ID)
	}
	claimed, err = db.GetNextPendingDownload(ctx)
	if err != nil || claimed == nil || claimed.BookID != other.ID {
		t.Fatalf("other claim = %+v, %v", claimed, err)
	}
	claimed, err = db.GetNextPendingDownload(ctx)
	if err != nil || claimed != nil {
		t.Fatalf("held claim = %+v, %v", claimed, err)
	}
	removed, err := db.FinishDownloadExclusion(ctx, "hold", true, true)
	if err != nil || removed != 1 {
		t.Fatalf("finish = %d, %v", removed, err)
	}
	waiting, err = db.GetBook(ctx, waiting.ID)
	if err != nil || waiting.Status != BookStatusNew || !waiting.ExcludeAutoDownload {
		t.Fatalf("waiting book = %+v, %v", waiting, err)
	}
	active, err = db.GetBook(ctx, active.ID)
	if err != nil || !active.ExcludeAutoDownload {
		t.Fatalf("active book = %+v, %v", active, err)
	}
	activeRows, err := db.ListDownloads(ctx, statusPtr(DownloadStatusActive))
	if err != nil || len(activeRows) != 2 {
		t.Fatalf("active rows = %+v, %v", activeRows, err)
	}
}

func TestExclusionHoldDismissAndExpiryReleaseWaitingJobs(t *testing.T) {
	for _, dismiss := range []bool{true, false} {
		t.Run(map[bool]string{true: "dismiss", false: "expiry"}[dismiss], func(t *testing.T) {
			db := newTestSQLite(t)
			ctx := context.Background()
			book := createQueueTestBook(t, db, "B0RELEASE")
			if err := db.EnqueueDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "hold", time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			if dismiss {
				if _, err := db.FinishDownloadExclusion(ctx, "hold", false, false); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := db.db.ExecContext(ctx, `UPDATE books SET exclusion_hold_until = ? WHERE id = ?`, time.Now().Unix()-1, book.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := db.FinishDownloadExclusion(ctx, "hold", true, true); !errors.Is(err, ErrExclusionHoldUnavailable) {
					t.Fatalf("expired confirmation error = %v", err)
				}
			}
			claimed, err := db.GetNextPendingDownload(ctx)
			if err != nil || claimed == nil || claimed.BookID != book.ID {
				t.Fatalf("claim after release = %+v, %v", claimed, err)
			}
			book, err = db.GetBook(ctx, book.ID)
			if err != nil || book.ExcludeAutoDownload {
				t.Fatalf("book after release = %+v, %v", book, err)
			}
		})
	}
}

func statusPtr(status DownloadStatus) *DownloadStatus { return &status }

func TestExclusionMigrationPreservesExistingBooksAndQueue(t *testing.T) {
	db := newTestSQLite(t)
	ctx := context.Background()
	book := createQueueTestBook(t, db, "B0UPGRADE")
	if err := db.EnqueueDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"016_auto_queue_discovery.down.sql", "015_deferred_automatic_hold.down.sql", "014_book_auto_download_exclusion.down.sql"} {
		down, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		for _, statement := range strings.Split(string(down), ";") {
			if strings.TrimSpace(statement) == "" {
				continue
			}
			if _, err := db.db.ExecContext(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.db.ExecContext(ctx, `UPDATE schema_migrations SET version = 13`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatalf("upgrade from version 13: %v", err)
	}
	got, err := db.GetBook(ctx, book.ID)
	if err != nil || got == nil || got.ExcludeAutoDownload {
		t.Fatalf("upgraded book = %+v, %v", got, err)
	}
	claimed, err := db.GetNextPendingDownload(ctx)
	if err != nil || claimed == nil || claimed.BookID != book.ID {
		t.Fatalf("claim after upgrade = %+v, %v", claimed, err)
	}
}

func testExclusionClaimRace(t *testing.T, db Database) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 12; i++ {
		book := &Book{ASIN: fmt.Sprintf("EXCLUSION_RACE_%02d", i), Title: "Race test", Status: BookStatusNew}
		if err := db.UpsertBook(ctx, book); err != nil {
			t.Fatal(err)
		}
		if err := db.EnqueueDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}); err != nil {
			t.Fatal(err)
		}
		var preview *ExclusionPreview
		var claimed *DownloadQueue
		var holdErr, claimErr error
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			preview, holdErr = db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "race-hold", time.Now().Add(time.Minute))
		}()
		go func() {
			defer wg.Done()
			<-start
			claimed, claimErr = db.GetNextPendingDownload(ctx)
		}()
		close(start)
		wg.Wait()
		if holdErr != nil || claimErr != nil {
			t.Fatalf("hold error %v, claim error %v", holdErr, claimErr)
		}
		switch {
		case preview.Waiting == 1 && claimed == nil:
		case len(preview.Active) == 1 && claimed != nil && claimed.BookID == book.ID:
		default:
			t.Fatalf("inconsistent race result: preview=%+v claim=%+v", preview, claimed)
		}
		if _, err := db.FinishDownloadExclusion(ctx, "race-hold", false, false); err != nil {
			t.Fatal(err)
		}
		if err := db.DeleteBook(ctx, book.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSQLiteExclusionClaimRace(t *testing.T) {
	testExclusionClaimRace(t, newTestSQLite(t))
}

func testExclusionEnqueueRace(t *testing.T, db Database) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 12; i++ {
		book := &Book{ASIN: fmt.Sprintf("EXCLUSION_ENQUEUE_%02d", i), Title: "Enqueue race", Status: BookStatusNew}
		if err := db.UpsertBook(ctx, book); err != nil {
			t.Fatal(err)
		}
		if _, err := db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "enqueue-hold", time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var queued bool
		var removed int
		var queueErr, finishErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			queued, queueErr = db.EnqueueAutomaticDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: book.ASIN})
		}()
		go func() {
			defer wg.Done()
			<-start
			removed, finishErr = db.FinishDownloadExclusion(ctx, "enqueue-hold", true, true)
		}()
		close(start)
		wg.Wait()
		if queueErr != nil || finishErr != nil {
			t.Fatalf("enqueue error %v, finish error %v", queueErr, finishErr)
		}
		if (queued && removed != 1) || (!queued && removed != 0) {
			t.Fatalf("queued = %v, removed = %d", queued, removed)
		}
		if item, err := db.GetNextPendingDownload(ctx); err != nil || item != nil {
			t.Fatalf("unexpected remaining job: %+v, %v", item, err)
		}
		got, err := db.GetBook(ctx, book.ID)
		if err != nil || !got.ExcludeAutoDownload || got.Status != BookStatusNew {
			t.Fatalf("book = %+v, %v", got, err)
		}
		if err := db.DeleteBook(ctx, book.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSQLiteExclusionEnqueueRace(t *testing.T) {
	testExclusionEnqueueRace(t, newTestSQLite(t))
}

func testExclusionManualEnqueueRace(t *testing.T, db Database) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 12; i++ {
		book := &Book{ASIN: fmt.Sprintf("EXCLUSION_MANUAL_%02d", i), Title: "Manual enqueue", Status: BookStatusNew}
		if err := db.UpsertBook(ctx, book); err != nil {
			t.Fatal(err)
		}
		if _, err := db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "manual-hold", time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		var queueErr, finishErr error
		var removed int
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			queueErr = db.EnqueueDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: book.ASIN})
		}()
		go func() {
			defer wg.Done()
			<-start
			removed, finishErr = db.FinishDownloadExclusion(ctx, "manual-hold", true, true)
		}()
		close(start)
		wg.Wait()
		if queueErr != nil || finishErr != nil {
			t.Fatalf("enqueue error %v, finish error %v", queueErr, finishErr)
		}
		got, err := db.GetBook(ctx, book.ID)
		if err != nil || !got.ExcludeAutoDownload {
			t.Fatalf("book = %+v, %v", got, err)
		}
		wantStatus := BookStatusQueued
		if removed == 1 {
			wantStatus = BookStatusNew
		}
		if got.Status != wantStatus {
			t.Fatalf("removed=%d, book status=%s, want %s", removed, got.Status, wantStatus)
		}
		if err := db.DeleteBook(ctx, book.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSQLiteExclusionManualEnqueueRace(t *testing.T) {
	testExclusionManualEnqueueRace(t, newTestSQLite(t))
}

func testExclusionReviewQueueBehavior(t *testing.T, db Database) {
	t.Helper()
	ctx := context.Background()
	createBook := func(asin string) *Book {
		t.Helper()
		book := &Book{ASIN: asin, Title: asin, Status: BookStatusNew}
		if err := db.UpsertBook(ctx, book); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.DeleteBook(context.Background(), book.ID) })
		return book
	}

	held := createBook("REVIEW_HOLD")
	if _, err := db.PrepareDownloadExclusion(ctx, []int64{held.ID}, "review-hold", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	item := &DownloadQueue{BookID: held.ID, ASIN: held.ASIN}
	if queued, err := db.EnqueueAutomaticDownload(ctx, item); err != nil || !queued {
		t.Fatalf("automatic enqueue during hold = %v, %v", queued, err)
	}
	if claimed, err := db.GetNextPendingDownload(ctx); err != nil || claimed != nil {
		t.Fatalf("deferred download claimed during hold = %+v, %v", claimed, err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "review-hold", false, false); err != nil {
		t.Fatal(err)
	}
	if claimed, err := db.GetNextPendingDownload(ctx); err != nil || claimed == nil || claimed.BookID != held.ID {
		t.Fatalf("deferred download after dismissal = %+v, %v", claimed, err)
	}

	active := createBook("REVIEW_REORGANIZING")
	if err := db.EnqueueDownload(ctx, &DownloadQueue{BookID: active.ID, ASIN: active.ASIN, Status: DownloadStatusReorganizing}); err != nil {
		t.Fatal(err)
	}
	preview, err := db.PrepareDownloadExclusion(ctx, []int64{active.ID}, "review-active", time.Now().Add(time.Minute))
	if err != nil || len(preview.Active) != 1 || preview.Active[0] != active.Title {
		t.Fatalf("reorganizing preview = %+v, %v", preview, err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "review-active", false, false); err != nil {
		t.Fatal(err)
	}

	excluded := createBook("REVIEW_EXCLUDED_RETRY")
	allowed := createBook("REVIEW_ALLOWED_RETRY")
	blocked := createBook("REVIEW_HELD_RETRY")
	failed := make(map[int64]*DownloadQueue)
	for _, book := range []*Book{excluded, allowed, blocked} {
		job := &DownloadQueue{BookID: book.ID, ASIN: book.ASIN, Status: DownloadStatusFailed}
		if err := db.EnqueueDownload(ctx, job); err != nil {
			t.Fatal(err)
		}
		failed[book.ID] = job
	}
	if _, err := db.PrepareDownloadExclusion(ctx, []int64{excluded.ID}, "review-excluded", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "review-excluded", true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PrepareDownloadExclusion(ctx, []int64{excluded.ID}, "review-restore-hold", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RestoreAutomaticDownloads(ctx, []int64{excluded.ID}); !errors.Is(err, ErrExclusionHoldUnavailable) {
		t.Fatalf("restore during hold = %v", err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "review-restore-hold", false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PrepareDownloadExclusion(ctx, []int64{blocked.ID}, "review-retry-hold", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if count, err := db.RetryAllDownloads(ctx); err != nil || count != 1 {
		t.Fatalf("bulk retry = %d, %v; want one eligible retry", count, err)
	}
	if err := db.RetryDownload(ctx, failed[excluded.ID].ID); err != nil {
		t.Fatalf("individual retry of excluded book: %v", err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "review-retry-hold", false, false); err != nil {
		t.Fatal(err)
	}
	if count, err := db.RetryAllDownloads(ctx); err != nil || count != 1 {
		t.Fatalf("bulk retry after dismissal = %d, %v", count, err)
	}
}

func TestSQLiteExclusionReviewQueueBehavior(t *testing.T) {
	testExclusionReviewQueueBehavior(t, newTestSQLite(t))
}

func testDeferredAutomaticDownloads(t *testing.T, db Database) {
	t.Helper()
	for _, mode := range []string{"cancel", "expiry", "keep", "remove", "manual", "retry", "expired-rehold"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			book := &Book{ASIN: "DEFERRED_" + mode, Title: mode, Status: BookStatusNew}
			if err := db.UpsertBook(ctx, book); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.DeleteBook(context.Background(), book.ID) })
			var failed *DownloadQueue
			if mode == "retry" {
				failed = &DownloadQueue{BookID: book.ID, ASIN: book.ASIN, Priority: 10, Status: DownloadStatusFailed}
				if err := db.EnqueueDownload(ctx, failed); err != nil {
					t.Fatal(err)
				}
			}
			preview, err := db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "deferred-hold", time.Now().Add(time.Minute))
			if err != nil || preview.Waiting != 0 {
				t.Fatalf("preview = %+v, %v", preview, err)
			}
			if queued, err := db.EnqueueAutomaticDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}); err != nil || !queued {
				t.Fatalf("defer automatic download = %v, %v", queued, err)
			}
			if item, err := db.GetNextPendingDownload(ctx); err != nil || item != nil {
				t.Fatalf("claim during hold = %+v, %v", item, err)
			}
			switch mode {
			case "manual":
				err := db.EnqueueDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: book.ASIN, Priority: 10})
				if !errors.Is(err, ErrDownloadAlreadyQueued) {
					t.Fatalf("manual override = %v", err)
				}
			case "retry":
				if err := db.RetryDownload(ctx, failed.ID); !errors.Is(err, ErrDownloadAlreadyQueued) {
					t.Fatalf("manual retry override = %v", err)
				}
			}
			if mode == "expiry" || mode == "expired-rehold" {
				switch store := db.(type) {
				case *SQLiteDB:
					_, err = store.db.ExecContext(ctx, `UPDATE books SET exclusion_hold_until = ? WHERE id = ?`, time.Now().Unix()-1, book.ID)
				case *PostgresDB:
					_, err = store.db.ExecContext(ctx, `UPDATE books SET exclusion_hold_until = $1 WHERE id = $2`, time.Now().Unix()-1, book.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
				if mode == "expired-rehold" {
					preview, err = db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "deferred-hold", time.Now().Add(time.Minute))
					if err != nil || preview.Waiting != 1 {
						t.Fatalf("new preview = %+v, %v", preview, err)
					}
				}
			}
			if mode != "expiry" {
				apply := mode != "cancel"
				removed, err := db.FinishDownloadExclusion(ctx, "deferred-hold", apply, mode == "remove")
				if err != nil {
					t.Fatal(err)
				}
				wantRemoved := 0
				if mode == "keep" || mode == "remove" {
					wantRemoved = 1
				}
				if removed != wantRemoved {
					t.Fatalf("removed %d jobs, want %d", removed, wantRemoved)
				}
			}
			item, err := db.GetNextPendingDownload(ctx)
			if err != nil {
				t.Fatal(err)
			}
			wantQueued := mode != "keep" && mode != "remove"
			if (item != nil) != wantQueued {
				t.Fatalf("claim after %s = %+v, want queued %v", mode, item, wantQueued)
			}
			if (mode == "manual" || mode == "retry") && item.Priority != 10 {
				t.Fatalf("manual priority = %d, want 10", item.Priority)
			}
			got, err := db.GetBook(ctx, book.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !wantQueued && got.Status != BookStatusNew {
				t.Fatalf("discarded deferred book status = %s", got.Status)
			}
		})
	}
}

func TestSQLiteDeferredAutomaticDownloads(t *testing.T) {
	testDeferredAutomaticDownloads(t, newTestSQLite(t))
}

func TestDeferredAutomaticDownloadSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deferred.db")
	db, err := NewSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	book := &Book{ASIN: "DEFERRED_RESTART", Title: "Deferred", Status: BookStatusNew}
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "restart-hold", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if queued, err := db.EnqueueAutomaticDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}); err != nil || !queued {
		t.Fatalf("defer automatic download = %v, %v", queued, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = NewSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.db.ExecContext(ctx, `UPDATE books SET exclusion_hold_until = ? WHERE id = ?`, time.Now().Unix()-1, book.ID); err != nil {
		t.Fatal(err)
	}
	item, err := db.GetNextPendingDownload(ctx)
	if err != nil || item == nil || item.BookID != book.ID {
		t.Fatalf("claim deferred download after restart = %+v, %v", item, err)
	}
}

func testSyncUpsertPreservesConcurrentQueueChanges(t *testing.T, db Database) {
	t.Helper()
	ctx := context.Background()
	book := &Book{ASIN: "REVIEW_SYNC_STATUS", Title: "Original", Status: BookStatusNew}
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteBook(context.Background(), book.ID) })
	if err := db.EnqueueDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}); err != nil {
		t.Fatal(err)
	}
	stale, err := db.GetBook(ctx, book.ID)
	if err != nil {
		t.Fatal(err)
	}
	observed := stale.Status
	if _, err := db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "sync-status", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "sync-status", true, true); err != nil {
		t.Fatal(err)
	}
	stale.Title = "Updated metadata"
	if err := db.UpsertBookFromSync(ctx, stale, &observed); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetBook(ctx, book.ID)
	if err != nil || got.Status != BookStatusNew || got.Title != stale.Title {
		t.Fatalf("sync after cancellation = %+v, %v", got, err)
	}

	stale = got
	observed = stale.Status
	if err := db.EnqueueDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertBookFromSync(ctx, stale, &observed); err != nil {
		t.Fatal(err)
	}
	got, err = db.GetBook(ctx, book.ID)
	if err != nil || got.Status != BookStatusQueued {
		t.Fatalf("sync after enqueue = %+v, %v", got, err)
	}

	fresh := &Book{ASIN: book.ASIN, Title: "Concurrent discovery", Status: BookStatusNew}
	if err := db.UpsertBookFromSync(ctx, fresh, nil); err != nil {
		t.Fatal(err)
	}
	got, err = db.GetBook(ctx, book.ID)
	if err != nil || got.Status != BookStatusQueued {
		t.Fatalf("concurrent discovery = %+v, %v", got, err)
	}
}

func TestSQLiteSyncUpsertPreservesConcurrentQueueChanges(t *testing.T) {
	testSyncUpsertPreservesConcurrentQueueChanges(t, newTestSQLite(t))
}

func testReconcileBookFilePreservesConcurrentState(t *testing.T, db Database) {
	t.Helper()
	ctx := context.Background()
	book := &Book{ASIN: "RECONCILE_CAS", Title: "Reconcile", Status: BookStatusNew}
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteBook(context.Background(), book.ID) })
	observed, err := db.GetBook(ctx, book.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBookStatus(ctx, book.ID, BookStatusProcessing); err != nil {
		t.Fatal(err)
	}
	updated, err := db.ReconcileBookFile(ctx, observed, BookStatusComplete, "/new.m4b", 50)
	if err != nil || updated {
		t.Fatalf("stale reconciliation = %v, %v", updated, err)
	}
	current, err := db.GetBook(ctx, book.ID)
	if err != nil || current.Status != BookStatusProcessing || current.FilePath != "" {
		t.Fatalf("book after stale reconciliation = %+v, %v", current, err)
	}
	updated, err = db.ReconcileBookFile(ctx, current, BookStatusComplete, "/new.m4b", 50)
	if err != nil || !updated {
		t.Fatalf("current reconciliation = %v, %v", updated, err)
	}
	current, err = db.GetBook(ctx, book.ID)
	if err != nil {
		t.Fatal(err)
	}
	updated, err = db.ReconcileBookFile(ctx, current, BookStatusComplete, "/newer.m4b", 70)
	if err != nil || !updated {
		t.Fatalf("new file reconciliation = %v, %v", updated, err)
	}
	updated, err = db.ReconcileBookFile(ctx, current, BookStatusNew, "", 0)
	if err != nil || updated {
		t.Fatalf("stale file reconciliation = %v, %v", updated, err)
	}
}

func TestSQLiteReconcileBookFilePreservesConcurrentState(t *testing.T) {
	testReconcileBookFilePreservesConcurrentState(t, newTestSQLite(t))
}

func TestManualEnqueueRollsBackWhenBookStatusUpdateFails(t *testing.T) {
	db := newTestSQLite(t)
	ctx := context.Background()
	book := createQueueTestBook(t, db, "ENQUEUE_ROLLBACK")
	if _, err := db.db.ExecContext(ctx, `CREATE TRIGGER reject_queued BEFORE UPDATE OF status ON books
		WHEN NEW.status = 'queued' BEGIN SELECT RAISE(ABORT, 'status update rejected'); END`); err != nil {
		t.Fatal(err)
	}
	if err := db.EnqueueDownload(ctx, &DownloadQueue{BookID: book.ID, ASIN: book.ASIN}); err == nil {
		t.Fatal("expected enqueue to fail")
	}
	rows, err := db.ListDownloads(ctx, nil)
	if err != nil || len(rows) != 0 {
		t.Fatalf("queue after rollback = %+v, %v", rows, err)
	}
}
