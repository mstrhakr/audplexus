package library

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/mstrhakr/audplexus/internal/database"
)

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
