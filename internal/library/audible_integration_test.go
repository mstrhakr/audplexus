package library

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mstrhakr/audplexus/internal/audnexus"
	"github.com/mstrhakr/audplexus/internal/database"
	audible "github.com/mstrhakr/go-audible"
)

type cooldownTestEnricher struct{}

type blockingRequeueDB struct {
	database.Database
	started chan struct{}
	release chan struct{}
}

func (db *blockingRequeueDB) RequeueRateLimitedDownload(ctx context.Context, item *database.DownloadQueue, reason string) error {
	close(db.started)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-db.release:
		return db.Database.RequeueRateLimitedDownload(ctx, item, reason)
	}
}

func (cooldownTestEnricher) EnrichMetadata(_ context.Context, book *database.Book) (*audnexus.EnrichedBook, error) {
	return &audnexus.EnrichedBook{Book: book}, nil
}

func TestRateLimitedSyncPreservesLibraryAndPausesOnlyItsAccount(t *testing.T) {
	ctx := context.Background()
	syncService := newTestSyncService(t)
	db := syncService.db
	credentials, err := json.Marshal(syncLicenseTestCredentials(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"sync-a", "sync-b"} {
		if err := db.CreateAudibleAccount(ctx, &database.AudibleAccount{
			ID: id, DisplayName: id, Marketplace: "us", Credentials: credentials, Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	book := &database.Book{ASIN: "SYNC_KEEP", Title: "Existing", Status: database.BookStatusNew}
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceBookAccounts(ctx, book.ASIN, []string{"sync-a", "sync-b"}); err != nil {
		t.Fatal(err)
	}
	var rateRequests, otherRequests atomic.Int32
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rateRequests.Add(1)
		w.Header().Set("Retry-After", "3600")
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	defer limited.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherRequests.Add(1)
		if r.URL.Query().Get("page") != "1" {
			_, _ = w.Write([]byte(`{"items":[],"total_results":1}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"asin":"SYNC_KEEP","title":"Changed","content_type":"audiobook"}],"total_results":1}`))
	}))
	defer other.Close()
	accounts := NewAccountManager(ctx, db, nil)
	accounts.ClientForAccount("sync-a").SetAPIEndpoint(limited.URL)
	accounts.ClientForAccount("sync-b").SetAPIEndpoint(other.URL)
	syncService.SetAccountManager(accounts)
	if _, err := syncService.runSync(ctx, SyncModeQuick); !errors.Is(err, audible.ErrRateLimited) {
		t.Fatalf("sync error = %v", err)
	}
	if rateRequests.Load() != 1 || otherRequests.Load() == 0 {
		t.Fatalf("requests to limited/other account = %d/%d", rateRequests.Load(), otherRequests.Load())
	}
	got, err := db.GetBook(ctx, book.ID)
	if err != nil || got == nil || got.Title != "Existing" {
		t.Fatalf("library after partial sync = %+v, %v", got, err)
	}
	history, err := db.GetLastSync(ctx)
	if err != nil || history == nil || history.Status != "partial" || !strings.Contains(history.Error, "rate limited") {
		t.Fatalf("sync history = %+v, %v", history, err)
	}
	filter := accounts.downloadAccountFilter()
	if filter.PrimaryAvailable || len(filter.Available) != 1 || filter.Available[0] != "sync-b" {
		t.Fatalf("account filter = %+v", filter)
	}
}

func TestRateLimitedDownloadSharesCooldownWithSyncAndSurvivesReload(t *testing.T) {
	ctx := context.Background()
	syncService := newTestSyncService(t)
	db := syncService.db
	credentials, err := json.Marshal(syncLicenseTestCredentials(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"account-a", "account-b"} {
		if err := db.CreateAudibleAccount(ctx, &database.AudibleAccount{
			ID: id, DisplayName: id, Marketplace: "us", Credentials: credentials, Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "3600")
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	defer upstream.Close()
	accounts := NewAccountManager(ctx, db, nil)
	accounts.ClientForAccount("account-a").SetAPIEndpoint(upstream.URL)
	syncService.SetAccountManager(accounts)
	for _, entry := range []struct {
		asin, account string
		priority      int
	}{
		{"RATE_A", "account-a", 10},
		{"RATE_B", "account-b", 1},
	} {
		book := &database.Book{ASIN: entry.asin, Title: entry.asin, Status: database.BookStatusNew}
		if err := db.UpsertBook(ctx, book); err != nil {
			t.Fatal(err)
		}
		if err := db.SetBookAccount(ctx, entry.asin, entry.account); err != nil {
			t.Fatal(err)
		}
		if err := db.EnqueueDownload(ctx, &database.DownloadQueue{BookID: book.ID, ASIN: entry.asin, Priority: entry.priority}); err != nil {
			t.Fatal(err)
		}
	}
	dm := NewDownloadManager(db, nil, nil, nil, nil, t.TempDir(), t.TempDir(), "", false, 1, 1, 1, nil, nil)
	dm.audnexus = cooldownTestEnricher{}
	dm.SetAccountManager(accounts)
	item, err := db.GetNextPendingDownloadForAccounts(ctx, accounts.downloadAccountFilter())
	if err != nil || item == nil || item.ASIN != "RATE_A" {
		t.Fatalf("initial claim = %+v, %v", item, err)
	}
	dm.handleDownloadStage(ctx, item)
	if requests.Load() != 1 {
		t.Fatalf("license requests = %d, want 1", requests.Load())
	}
	pending := database.DownloadStatusPending
	rows, err := db.ListDownloads(ctx, &pending)
	if err != nil || len(rows) != 2 || rows[0].ASIN != "RATE_A" || rows[0].Error == "" {
		t.Fatalf("pending after 429 = %+v, %v", rows, err)
	}
	cooldowns := dm.PipelineSnapshot(ctx).AccountCooldowns
	if len(cooldowns) != 1 || cooldowns[0].AccountID != "account-a" || cooldowns[0].Until == nil {
		t.Fatalf("pipeline cooldowns = %+v", cooldowns)
	}
	book, err := db.GetBook(ctx, item.BookID)
	if err != nil || book.Status != database.BookStatusQueued {
		t.Fatalf("rate-limited book = %+v, %v", book, err)
	}

	next, err := db.GetNextPendingDownloadForAccounts(ctx, accounts.downloadAccountFilter())
	if err != nil || next == nil || next.ASIN != "RATE_B" {
		t.Fatalf("other account claim = %+v, %v", next, err)
	}
	_, _, err = accounts.ClientForAccount("account-a").GetAllLibraryWithTotal(ctx)
	if !errors.Is(err, audible.ErrRateLimited) || requests.Load() != 1 {
		t.Fatalf("sync request during cooldown = %v; upstream requests = %d", err, requests.Load())
	}
	if err := accounts.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	accounts.ClientForAccount("account-a").SetAPIEndpoint(upstream.URL)
	_, _, err = accounts.ClientForAccount("account-a").GetAllLibraryWithTotal(ctx)
	if !errors.Is(err, audible.ErrRateLimited) || requests.Load() != 1 {
		t.Fatalf("request after reload = %v; upstream requests = %d", err, requests.Load())
	}
	restarted := NewAccountManager(ctx, db, nil)
	if filter := restarted.downloadAccountFilter(); filter.PrimaryAvailable || len(filter.Available) != 1 || filter.Available[0] != "account-b" {
		t.Fatalf("filter after restart = %+v", filter)
	}
}

func TestSignedCDNRateLimitDoesNotPauseAudibleAPI(t *testing.T) {
	ctx := context.Background()
	db := newTestSyncService(t).db
	credentials, err := json.Marshal(syncLicenseTestCredentials(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAudibleAccount(ctx, &database.AudibleAccount{
		ID: "cdn-account", DisplayName: "CDN account", Marketplace: "us", Credentials: credentials, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	var serverURL string
	var signedCDN atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cdn" {
			signedCDN.Store(r.Header.Get("x-adp-signature") != "")
			http.Error(w, "CDN rate limit", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"content_license":{"status_code":"Granted","content_url":"` + serverURL + `/cdn"}}`))
	}))
	defer upstream.Close()
	serverURL = upstream.URL
	accounts := NewAccountManager(ctx, db, nil)
	client := accounts.ClientForAccount("cdn-account")
	client.SetAPIEndpoint(upstream.URL)
	writer := &fileDownloadWriter{asin: "CDN_TEST", downloadDir: t.TempDir()}
	_, err = client.DownloadBookWithOptions(ctx, "CDN_TEST", writer)
	if err == nil || errors.Is(err, audible.ErrRateLimited) || !signedCDN.Load() {
		t.Fatalf("signed CDN error = %v, signed = %v", err, signedCDN.Load())
	}
	if cooldowns := accounts.Cooldowns(); len(cooldowns) != 0 {
		t.Fatalf("CDN 429 incorrectly paused account: %+v", cooldowns)
	}
}

func TestCancelWaitsForRateLimitRequeue(t *testing.T) {
	ctx := context.Background()
	db := &blockingRequeueDB{Database: newTestSyncService(t).db, started: make(chan struct{}), release: make(chan struct{})}
	credentials, err := json.Marshal(syncLicenseTestCredentials(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAudibleAccount(ctx, &database.AudibleAccount{
		ID: "cancel-account", DisplayName: "Account", Marketplace: "us", Credentials: credentials, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	book := &database.Book{ASIN: "CANCEL_RATE", Title: "Cancel", Status: database.BookStatusNew}
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	if err := db.EnqueueDownload(ctx, &database.DownloadQueue{BookID: book.ID, ASIN: book.ASIN}); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3600")
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	defer upstream.Close()
	accounts := NewAccountManager(ctx, db, nil)
	accounts.Primary().SetAPIEndpoint(upstream.URL)
	dm := NewDownloadManager(db, nil, nil, nil, nil, t.TempDir(), t.TempDir(), "", false, 1, 1, 1, nil, nil)
	dm.audnexus = cooldownTestEnricher{}
	dm.SetAccountManager(accounts)
	item, err := db.GetNextPendingDownloadForAccounts(ctx, accounts.downloadAccountFilter())
	if err != nil || item == nil {
		t.Fatalf("claim = %+v, %v", item, err)
	}
	stageDone := make(chan struct{})
	go func() { dm.handleDownloadStage(ctx, item); close(stageDone) }()
	<-db.started
	cancelDone := make(chan bool, 1)
	go func() { cancelDone <- dm.CancelActiveDownload(book.ASIN) }()
	select {
	case <-cancelDone:
		close(db.release)
		<-stageDone
		t.Fatal("cancellation returned before requeue completed")
	case <-time.After(100 * time.Millisecond):
	}
	close(db.release)
	if cancelled := <-cancelDone; cancelled {
		t.Fatal("requeued item should no longer be active")
	}
	<-stageDone
	if err := db.CancelDownload(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	pending := database.DownloadStatusPending
	rows, err := db.ListDownloads(ctx, &pending)
	if err != nil || len(rows) != 0 {
		t.Fatalf("pending after cancellation = %+v, %v", rows, err)
	}
}
