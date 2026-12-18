package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/mstrhakr/audplexus/internal/database"
)

type automaticEnqueueFailureDB struct {
	database.Database
}

func (automaticEnqueueFailureDB) EnqueueAutomaticDownload(context.Context, *database.DownloadQueue) (bool, error) {
	return false, errors.New("enqueue unavailable")
}

func TestActivePipelineItemsIncludesConversionButNotWaitingWork(t *testing.T) {
	manager := NewDownloadManager(nil, nil, nil, nil, nil, "", "", "", false, 1, 1, 1, nil, nil)
	manager.updatePipelineState(DownloadEvent{ASIN: "CONVERT", BookID: 1, Title: "Converting", Type: "stage", Stage: "converting"})
	manager.updatePipelineState(DownloadEvent{ASIN: "WAITING", BookID: 2, Type: "stage", Stage: "waiting_moving"})
	items := manager.ActivePipelineItems()
	if len(items) != 1 || items[0].BookID != 1 || items[0].Stage != "converting" {
		t.Fatalf("active pipeline items = %+v", items)
	}
	manager.updatePipelineState(DownloadEvent{ASIN: "CONVERT", BookID: 1, Type: "complete"})
	if items := manager.ActivePipelineItems(); len(items) != 0 {
		t.Fatalf("completed conversion remains active: %+v", items)
	}
}

func TestQueueNewBooksSkipsExcludedBacklogBeforeLimit(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "books.db")
	db, err := database.NewSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	seedDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer seedDB.Close()
	tx, err := seedDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO books (asin, title, status, purchase_date, release_date) VALUES (?, ?, ?, ?, ?) RETURNING id`)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, 0, 1001)
	var first *database.Book
	for i := 0; i < 1001; i++ {
		book := &database.Book{
			ASIN: fmt.Sprintf("EXCLUDED%04d", i), Title: "Excluded", Status: database.BookStatusNew,
			PurchaseDate: time.Now(),
		}
		if err := stmt.QueryRowContext(ctx, book.ASIN, book.Title, book.Status, book.PurchaseDate, book.PurchaseDate).Scan(&book.ID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, book.ID)
		if first == nil {
			first = book
		}
	}
	eligible := &database.Book{ASIN: "ELIGIBLE", Title: "Eligible", Status: database.BookStatusNew, PurchaseDate: time.Now().Add(-time.Hour)}
	if err := stmt.QueryRowContext(ctx, eligible.ASIN, eligible.Title, eligible.Status, eligible.PurchaseDate, eligible.PurchaseDate).Scan(&eligible.ID); err != nil {
		t.Fatal(err)
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PrepareDownloadExclusion(ctx, ids, "backlog", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "backlog", true, false); err != nil {
		t.Fatal(err)
	}
	manager := NewDownloadManager(db, nil, nil, nil, nil, "", t.TempDir(), "", false, 1, 1, 1, nil, nil)
	count, err := manager.QueueNewBooksLimit(ctx, 1)
	if err != nil || count != 1 {
		t.Fatalf("automatic queue = %d, %v", count, err)
	}
	rows, err := db.ListDownloads(ctx, nil)
	if err != nil || len(rows) != 1 || rows[0].BookID != eligible.ID {
		t.Fatalf("queued downloads = %+v, %v", rows, err)
	}
	queued, err := manager.QueueBook(ctx, first.ID, first.ASIN, 0)
	if err != nil || !queued {
		t.Fatalf("manual queue of excluded book = %v, %v", queued, err)
	}
	got, err := db.GetBook(ctx, first.ID)
	if err != nil || !got.ExcludeAutoDownload {
		t.Fatalf("manual download cleared exclusion: %+v, %v", got, err)
	}
}

func TestQueueDiscoveredBooksDefersFutureReleaseAndKeepsPendingOnFailure(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	makeBook := func(asin string, releaseDate time.Time, pending bool) *database.Book {
		book := &database.Book{
			ASIN: asin, Title: asin, Status: database.BookStatusNew, ReleaseDate: releaseDate,
			AutoQueueDiscoveryPending: pending,
		}
		var err error
		if pending {
			err = db.UpsertBookFromSync(ctx, book, nil)
		} else {
			err = db.UpsertBook(ctx, book)
		}
		if err != nil {
			t.Fatal(err)
		}
		return book
	}

	backlog := makeBook("BACKLOG", time.Now().Add(-time.Hour), false)
	ready := makeBook("DISCOVERED_READY", time.Now().Add(-time.Hour), true)
	preorder := makeBook("DISCOVERED_PREORDER", time.Now().Add(24*time.Hour), true)
	excluded := makeBook("DISCOVERED_EXCLUDED", time.Now().Add(-time.Hour), true)
	if _, err := db.PrepareDownloadExclusion(ctx, []int64{excluded.ID}, "excluded", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "excluded", true, false); err != nil {
		t.Fatal(err)
	}

	manager := NewDownloadManager(db, nil, nil, nil, nil, "", t.TempDir(), "", false, 1, 1, 1, nil, nil)
	queued, err := manager.QueueDiscoveredBooks(ctx)
	if err != nil || queued != 1 {
		t.Fatalf("first discovery queue = %d, %v; want only ready title", queued, err)
	}
	if jobs, err := db.ListDownloads(ctx, nil); err != nil || len(jobs) != 1 || jobs[0].BookID != ready.ID {
		t.Fatalf("first discovery jobs = %+v, %v", jobs, err)
	}
	for _, id := range []int64{preorder.ID, excluded.ID} {
		book, err := db.GetBook(ctx, id)
		if err != nil || book == nil || !book.AutoQueueDiscoveryPending {
			t.Fatalf("pending book %d = %+v, %v", id, book, err)
		}
	}

	preorder, _ = db.GetBook(ctx, preorder.ID)
	preorder.ReleaseDate = time.Now().Add(-time.Hour)
	status := database.BookStatusNew
	if err := db.UpsertBookFromSync(ctx, preorder, &status); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RestoreAutomaticDownloads(ctx, []int64{excluded.ID}); err != nil {
		t.Fatal(err)
	}
	queued, err = manager.QueueDiscoveredBooks(ctx)
	if err != nil || queued != 2 {
		t.Fatalf("queue after release and inclusion = %d, %v; want 2", queued, err)
	}
	if jobs, err := db.ListDownloads(ctx, nil); err != nil || len(jobs) != 3 {
		t.Fatalf("all discovery jobs = %+v, %v", jobs, err)
	}
	backlogAfter, err := db.GetBook(ctx, backlog.ID)
	if err != nil || backlogAfter.Status != database.BookStatusNew {
		t.Fatalf("backlog book was automatically queued: %+v, %v", backlogAfter, err)
	}

	failedDB := automaticEnqueueFailureDB{Database: db}
	failedBook := makeBook("DISCOVERED_QUEUE_ERROR", time.Time{}, true)
	failedManager := NewDownloadManager(failedDB, nil, nil, nil, nil, "", t.TempDir(), "", false, 1, 1, 1, nil, nil)
	if queued, err := failedManager.QueueDiscoveredBooks(ctx); err == nil || queued != 0 {
		t.Fatalf("failed queue = %d, %v; want reported error", queued, err)
	}
	failedBook, err = db.GetBook(ctx, failedBook.ID)
	if err != nil || failedBook == nil || !failedBook.AutoQueueDiscoveryPending {
		t.Fatalf("discovery pending after enqueue error = %+v, %v", failedBook, err)
	}
}
