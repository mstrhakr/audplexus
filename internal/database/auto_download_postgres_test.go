package database

import (
	"context"
	"os"
	"testing"
	"time"
)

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
