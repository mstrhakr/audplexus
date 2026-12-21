package web

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mstrhakr/audplexus/internal/database"
	"github.com/mstrhakr/audplexus/internal/library"
	audible "github.com/mstrhakr/go-audible"
)

func TestProbeAudibleLibraryCoveragePages(t *testing.T) {
	first := make([]audible.Book, 50)
	second := make([]audible.Book, 70)
	for i := range first {
		first[i] = coverageProbeBook(i, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -i))
	}
	for i := range second {
		index := len(first) + i
		second[i] = coverageProbeBook(index, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -index))
	}
	second[5].Title = "We Are Legion (We Are Bob): Book 1"

	fetchPage := func(_ context.Context, page, pageSize int) (*audible.Library, error) {
		switch {
		case page == 1 && pageSize == audibleCoverageSamplePageSize:
			return &audible.Library{Items: append(append([]audible.Book(nil), first...), second[:50]...), TotalResults: 120}, nil
		case page == 1 && pageSize == audibleCoveragePageSize:
			return &audible.Library{Items: first, TotalResults: 120}, nil
		case page == 2 && pageSize == audibleCoveragePageSize:
			return &audible.Library{Items: second[:50], TotalResults: 120}, nil
		case page == 3 && pageSize == audibleCoveragePageSize:
			return &audible.Library{Items: second[50:], TotalResults: 120}, nil
		case page == 4 && pageSize == audibleCoveragePageSize:
			return &audible.Library{TotalResults: 120}, nil
		default:
			return nil, fmt.Errorf("unexpected request page=%d size=%d", page, pageSize)
		}
	}

	got, err := probeAudibleLibraryCoveragePages(context.Background(), fetchPage)
	if err != nil {
		t.Fatal(err)
	}
	if got.PageSizeProbe.Requested != 100 || got.PageSizeProbe.Returned != 100 {
		t.Fatalf("page-size probe = %+v", got.PageSizeProbe)
	}
	if !got.FullFetchComplete || got.ReportedTotal != 120 || got.UniqueIDs != 120 || got.FullPagesFetched != 4 || got.APIRequests != 5 {
		t.Fatalf("full retrieval summary = %+v", got)
	}
	if !got.TargetFound || got.TargetOnFirstPage || !got.TargetOnSamplePage || got.TargetPage != 2 {
		t.Fatalf("target position = found:%v first:%v sample:%v page:%d", got.TargetFound, got.TargetOnFirstPage, got.TargetOnSamplePage, got.TargetPage)
	}
	if got.PurchaseDateOutOfOrder != 0 {
		t.Fatalf("purchase-date order violations = %d, want 0", got.PurchaseDateOutOfOrder)
	}
}

func TestProbeAudibleLibraryCoverageContinuesPastReportedTotal(t *testing.T) {
	fetchPage := func(_ context.Context, page, _ int) (*audible.Library, error) {
		switch page {
		case 1:
			return &audible.Library{Items: []audible.Book{{ASIN: "B000000001"}}, TotalResults: 1}, nil
		case 2:
			return &audible.Library{Items: []audible.Book{{ASIN: "B000000002"}}, TotalResults: 1}, nil
		case 3:
			return &audible.Library{TotalResults: 1}, nil
		default:
			return nil, fmt.Errorf("unexpected page %d", page)
		}
	}

	got, err := probeAudibleLibraryCoveragePages(context.Background(), fetchPage)
	if err != nil {
		t.Fatal(err)
	}
	if !got.FullFetchComplete || got.CompletionReason != "empty_page" || !got.ReportedTotalUndercount || got.UniqueIDs != 2 || got.APIRequests != 4 {
		t.Fatalf("underreported total result = %+v", got)
	}
}

func TestProbeAudibleLibraryCoverageRejectsMissingPageResponse(t *testing.T) {
	fetchPage := func(_ context.Context, page, _ int) (*audible.Library, error) {
		if page == 1 {
			return &audible.Library{Items: []audible.Book{{ASIN: "B000000001"}}}, nil
		}
		return nil, nil
	}

	_, err := probeAudibleLibraryCoveragePages(context.Background(), fetchPage)
	if err == nil || !strings.Contains(err.Error(), "page 2 returned no response") {
		t.Fatalf("missing page response error = %v", err)
	}
}

func TestProbeAudibleLibraryCoverageReportsIncompleteAndDateIssues(t *testing.T) {
	first := []audible.Book{
		{ASIN: "B000000001", PurchaseDate: "2025-01-01"},
		{ASIN: "B000000002", PurchaseDate: "2026-01-01"},
		{ASIN: "B000000003"},
	}
	fetchPage := func(_ context.Context, page, _ int) (*audible.Library, error) {
		if page == 1 {
			return &audible.Library{Items: first, TotalResults: 4}, nil
		}
		return &audible.Library{TotalResults: 4}, nil
	}

	got, err := probeAudibleLibraryCoveragePages(context.Background(), fetchPage)
	if err != nil {
		t.Fatal(err)
	}
	if got.FullFetchComplete || got.CompletionReason != "empty_page_before_reported_total" {
		t.Fatalf("incomplete result = %+v", got)
	}
	if got.PurchaseDateOutOfOrder != 1 || got.PurchaseDateMissing != 1 {
		t.Fatalf("date summary = %+v", got)
	}
}

func coverageProbeBook(index int, purchaseDate time.Time) audible.Book {
	return audible.Book{
		ASIN:         fmt.Sprintf("B%09d", index+1),
		Title:        fmt.Sprintf("Synthetic title %d", index),
		PurchaseDate: purchaseDate.Format("2006-01-02"),
	}
}

type failedCoverageSnapshotDB struct {
	database.Database
}

func (db failedCoverageSnapshotDB) ListBooks(context.Context, database.BookFilter) ([]database.Book, int, error) {
	return nil, 0, fmt.Errorf("snapshot unavailable")
}

type failedCoverageSyncDB struct {
	database.Database
}

func (db failedCoverageSyncDB) CreateSync(context.Context, *database.SyncHistory) error {
	return fmt.Errorf("sync history unavailable")
}

func TestHandleAudibleLibraryCoverageSyncReportsOwnershipChanges(t *testing.T) {
	ctx := context.Background()
	db := newWebTestDB(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := json.Marshal(&audible.Credentials{
		ADPToken: "synthetic-token", AccessToken: "synthetic-access", ExpiresAt: time.Now().Add(time.Hour),
		DevicePrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
	})
	if err != nil {
		t.Fatal(err)
	}
	account := &database.AudibleAccount{ID: "private-account", DisplayName: "Private account name", Marketplace: "us", Credentials: credentials, Enabled: true}
	if err := db.CreateAudibleAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, library.SettingKeyAutoQueueMode, string(library.AutoQueueMissing)); err != nil {
		t.Fatal(err)
	}
	old := &database.Book{ASIN: "B000000002", Title: "Old private title", Status: database.BookStatusUnavailable}
	if err := db.UpsertBook(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceBookAccounts(ctx, old.ASIN, []string{account.ID}); err != nil {
		t.Fatal(err)
	}
	accounts := library.NewAccountManager(ctx, db, nil)
	incomplete := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		total := 1
		if incomplete {
			total = 5
		}
		if r.URL.Query().Get("page") == "1" {
			_, _ = fmt.Fprintf(w, `{"items":[{"asin":"B000000001","title":"Private title","content_type":"audiobook","purchase_date":"2025-01-01"}],"total_results":%d}`, total)
		} else {
			_, _ = fmt.Fprintf(w, `{"items":[],"total_results":%d}`, total)
		}
	}))
	defer upstream.Close()
	accounts.ClientForAccount(account.ID).SetAPIEndpoint(upstream.URL)
	syncService := library.NewSyncService(db, nil, t.TempDir())
	syncService.SetAccountManager(accounts)
	downloads := library.NewDownloadManager(db, nil, nil, nil, nil, "", t.TempDir(), "", false, 1, 1, 1, nil, nil)
	server := &Server{db: db, accounts: accounts, sync: syncService, downloads: downloads}
	if !syncService.BeginLibraryCoverageProbe() {
		t.Fatal("could not acquire probe lock")
	}
	conflict := httptest.NewRecorder()
	conflictContext, _ := gin.CreateTestContext(conflict)
	conflictContext.Request = httptest.NewRequest(http.MethodPost, "/api/diagnostics/library-coverage-sync", nil)
	server.handleAudibleLibraryCoverageSync(conflictContext)
	syncService.EndLibraryCoverageProbe()
	if conflict.Code != http.StatusConflict {
		t.Fatalf("concurrent diagnostic status = %d", conflict.Code)
	}
	failedServer := *server
	failedServer.db = failedCoverageSnapshotDB{Database: db}
	failed := httptest.NewRecorder()
	failedContext, _ := gin.CreateTestContext(failed)
	failedContext.Request = httptest.NewRequest(http.MethodPost, "/api/diagnostics/library-coverage-sync", nil)
	failedServer.handleAudibleLibraryCoverageSync(failedContext)
	if failed.Code != http.StatusInternalServerError || !syncService.GetProgress().StartedAt.IsZero() {
		t.Fatalf("failed snapshot should not start sync: %d %s", failed.Code, failed.Body.String())
	}
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/diagnostics/library-coverage-sync", nil)
	server.handleAudibleLibraryCoverageSync(c)
	if response.Code != http.StatusOK {
		t.Fatalf("diagnostic status = %d: %s", response.Code, response.Body.String())
	}
	for _, privateValue := range []string{"private-account", "Private account name", "B000000001", "B000000002", "Private title"} {
		if strings.Contains(response.Body.String(), privateValue) {
			t.Fatalf("diagnostic exposed %q: %s", privateValue, response.Body.String())
		}
	}
	var report struct {
		Sync struct {
			Status        string `json:"status"`
			AutoQueueMode string `json:"auto_queue_mode"`
			QueueStatus   string `json:"queue_status"`
			Queued        int    `json:"queued"`
		} `json:"sync"`
		Before           coverageSnapshot             `json:"before"`
		After            coverageSnapshot             `json:"after"`
		OwnershipChanges []coverageOwnershipChange    `json:"ownership_changes"`
		Coverage         audibleLibraryCoverageReport `json:"coverage"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Sync.Status != "complete" || report.Sync.AutoQueueMode != "missing" || report.Sync.QueueStatus != "complete" || report.Sync.Queued != 1 {
		t.Fatalf("sync result = %+v; response %s", report.Sync, response.Body.String())
	}
	if report.Before.BooksTotal != 1 || report.After.BooksTotal != 1 || len(report.Before.Accounts) != 1 || report.Before.Accounts[0] != 1 || len(report.After.Accounts) != 1 || report.After.Accounts[0] != 1 {
		t.Fatalf("ownership snapshots = %+v -> %+v", report.Before, report.After)
	}
	if len(report.After.OrphanedOwners) != 1 || report.After.OrphanedOwners[0] != 1 {
		t.Fatalf("orphaned ownership = %+v", report.After.OrphanedOwners)
	}
	if len(report.OwnershipChanges) != 1 {
		t.Fatalf("ownership changes = %+v", report.OwnershipChanges)
	}
	change := report.OwnershipChanges[0]
	if change.Added != 1 || change.Removed != 1 || change.APINotOwned == nil || *change.APINotOwned != 0 || change.OwnedNotAPI == nil || *change.OwnedNotAPI != 0 {
		t.Fatalf("ownership change = %+v", change)
	}
	if len(report.Coverage.Accounts) != 1 || !report.Coverage.Accounts[0].FullFetchComplete {
		t.Fatalf("coverage = %+v", report.Coverage)
	}

	incomplete = true
	response = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/diagnostics/library-coverage-sync", nil)
	server.handleAudibleLibraryCoverageSync(c)
	if response.Code != http.StatusOK {
		t.Fatalf("incomplete diagnostic status = %d: %s", response.Code, response.Body.String())
	}
	report.OwnershipChanges = nil
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Coverage.Accounts[0].FullFetchComplete || len(report.OwnershipChanges) != 1 ||
		report.OwnershipChanges[0].APINotOwned != nil || report.OwnershipChanges[0].OwnedNotAPI != nil {
		t.Fatalf("incomplete coverage must not report API ownership gaps: %s", response.Body.String())
	}

	failedSync := library.NewSyncService(failedCoverageSyncDB{Database: db}, nil, t.TempDir())
	failedSync.SetAccountManager(accounts)
	failedServer = *server
	failedServer.sync = failedSync
	response = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/diagnostics/library-coverage-sync", nil)
	failedServer.handleAudibleLibraryCoverageSync(c)
	if response.Code != http.StatusOK {
		t.Fatalf("failed sync diagnostic status = %d: %s", response.Code, response.Body.String())
	}
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Sync.Status != "failed" || report.Sync.QueueStatus != "skipped_sync_error" {
		t.Fatalf("failed sync should skip queue: %s", response.Body.String())
	}
}

func TestHandleAudibleLibraryCoverageProbeReturnsRedactedSummary(t *testing.T) {
	ctx := context.Background()
	db := newWebTestDB(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := json.Marshal(&audible.Credentials{
		ADPToken: "synthetic-token", AccessToken: "synthetic-access", ExpiresAt: time.Now().Add(time.Hour),
		DevicePrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
	})
	if err != nil {
		t.Fatal(err)
	}
	account := &database.AudibleAccount{ID: "synthetic-account", DisplayName: "Private account name", Marketplace: "us", Credentials: credentials, Enabled: true}
	if err := db.CreateAudibleAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	accounts := library.NewAccountManager(ctx, db, nil)
	var requests int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "1" {
			_, _ = w.Write([]byte(`{"items":[{"asin":"B000000001","title":"We Are Legion (We Are Bob): Book 1","purchase_date":"2025-01-01"}],"total_results":1}`))
		} else {
			_, _ = w.Write([]byte(`{"items":[],"total_results":1}`))
		}
	}))
	defer upstream.Close()
	accounts.ClientForAccount(account.ID).SetAPIEndpoint(upstream.URL)

	server := &Server{accounts: accounts, sync: library.NewSyncService(nil, nil, "")}
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/diagnostics/library-coverage", nil)
	server.handleAudibleLibraryCoverageProbe(c)

	if response.Code != http.StatusOK {
		t.Fatalf("probe status = %d: %s", response.Code, response.Body.String())
	}
	if requests != 3 {
		t.Fatalf("API requests = %d, want sample + first full page + empty page", requests)
	}
	for _, privateValue := range []string{"synthetic-account", "Private account name", "B000000001", "We Are Legion"} {
		if strings.Contains(response.Body.String(), privateValue) {
			t.Fatalf("probe response exposed %q: %s", privateValue, response.Body.String())
		}
	}
	var report audibleLibraryCoverageReport
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.PreordersTested || report.DelayedAdditionsTested || len(report.Accounts) != 1 {
		t.Fatalf("probe limitations/accounts = %+v", report)
	}
	result := report.Accounts[0]
	if !result.FullFetchComplete || !result.TargetFound || !result.TargetOnFirstPage || !result.TargetOnSamplePage {
		t.Fatalf("probe account result = %+v", result)
	}
}
