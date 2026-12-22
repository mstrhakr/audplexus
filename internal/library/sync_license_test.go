package library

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/mstrhakr/audplexus/internal/database"
	audible "github.com/mstrhakr/go-audible"
)

func syncLicenseTestCredentials(t *testing.T) *audible.Credentials {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return &audible.Credentials{
		ADPToken: "synthetic-token", AccessToken: "synthetic-access", CustomerID: "synthetic-customer",
		ExpiresAt:        time.Now().Add(time.Hour),
		DevicePrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
	}
}

func TestSyncRefreshesOneThousandTitlesWithoutRequestingLicenses(t *testing.T) {
	ctx := context.Background()
	service := newTestSyncService(t)
	items := make([]map[string]string, 1000)
	for i := range items {
		items[i] = map[string]string{"asin": fmt.Sprintf("B%09d", i), "title": fmt.Sprintf("Synthetic title %d", i), "content_type": "audiobook"}
	}
	body, err := json.Marshal(map[string]any{"items": items, "total_results": len(items)})
	if err != nil {
		t.Fatal(err)
	}
	var licenseRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/licenserequest") {
			licenseRequests.Add(1)
			_, _ = w.Write([]byte(`{"content_license":{"status_code":"Denied"}}`))
			return
		}
		if r.URL.Query().Get("page") != "1" {
			_, _ = w.Write([]byte(`{"items":[],"total_results":1000}`))
			return
		}
		_, _ = w.Write(body)
	}))
	defer upstream.Close()
	client := audible.NewClient(audible.MarketplaceUS)
	client.SetAPIEndpoint(upstream.URL)
	client.SetCredentials(syncLicenseTestCredentials(t))
	service.client = client
	for pass := 0; pass < 2; pass++ {
		added, err := service.doAudibleSync(ctx, &database.SyncHistory{})
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if pass == 0 {
			want = len(items)
		}
		if added != want {
			t.Fatalf("sync %d added %d titles, want %d", pass+1, added, want)
		}
		if licenseRequests.Load() != 0 {
			t.Fatalf("sync %d made %d license requests", pass+1, licenseRequests.Load())
		}
		if pass == 0 {
			fresh, _ := service.db.GetBookByASIN(ctx, "B000000002")
			if fresh.Status != database.BookStatusNew || !fresh.AutoQueueDiscoveryPending {
				t.Fatalf("new library item = %+v, want pending discovery", fresh)
			}
			// Refresh must preserve both a saved file and a historical denial.
			complete, _ := service.db.GetBookByASIN(ctx, "B000000000")
			complete.Status = database.BookStatusComplete
			complete.FilePath = "/library/saved.m4b"
			complete.FileSize = 123
			if err := service.db.UpsertBook(ctx, complete); err != nil {
				t.Fatal(err)
			}
			denied, _ := service.db.GetBookByASIN(ctx, "B000000001")
			denied.Status = database.BookStatusUnavailable
			denied.UnavailableReason = "historical denial"
			if err := service.db.UpsertBook(ctx, denied); err != nil {
				t.Fatal(err)
			}
		}
	}
	if licenseRequests.Load() != 0 {
		t.Fatalf("sync requested %d licenses, want zero", licenseRequests.Load())
	}
	saved, _ := service.db.GetBookByASIN(ctx, "B000000000")
	denied, _ := service.db.GetBookByASIN(ctx, "B000000001")
	if saved.Status != database.BookStatusComplete || saved.FilePath != "/library/saved.m4b" || saved.FileSize != 123 {
		t.Fatalf("sync changed saved file metadata: %+v", saved)
	}
	if denied.Status != database.BookStatusUnavailable || denied.UnavailableReason != "historical denial" {
		t.Fatalf("sync changed historical denial: %+v", denied)
	}
}

type syncUpsertFailureDB struct {
	database.Database
	failASIN string
}

func (db syncUpsertFailureDB) UpsertBookFromSync(ctx context.Context, book *database.Book, observed *database.BookStatus) error {
	if book.ASIN == db.failASIN {
		return fmt.Errorf("synthetic write failure")
	}
	return db.Database.UpsertBookFromSync(ctx, book, observed)
}

func TestSyncPartialBookWriteRetainsDiscoveriesAndSkipsPruning(t *testing.T) {
	ctx := context.Background()
	service := newTestSyncService(t)
	stale := &database.Book{ASIN: "STALE", Title: "Existing", Status: database.BookStatusNew}
	if err := service.db.UpsertBook(ctx, stale); err != nil {
		t.Fatal(err)
	}
	store := service.db
	service.db = syncUpsertFailureDB{Database: store, failASIN: "WRITE_FAIL"}

	body := `{"items":[{"asin":"DISCOVERY_OK","title":"New title","content_type":"audiobook"},{"asin":"WRITE_FAIL","title":"Failed title","content_type":"audiobook"}],"total_results":2}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") != "1" {
			_, _ = w.Write([]byte(`{"items":[],"total_results":2}`))
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer upstream.Close()
	client := audible.NewClient(audible.MarketplaceUS)
	client.SetAPIEndpoint(upstream.URL)
	client.SetCredentials(syncLicenseTestCredentials(t))
	service.client = client

	added, err := service.doAudibleSync(ctx, &database.SyncHistory{})
	if err == nil || added != 1 {
		t.Fatalf("partial sync = added %d, err %v; want one persisted discovery and an error", added, err)
	}
	found, err := store.GetBookByASIN(ctx, "DISCOVERY_OK")
	if err != nil || found == nil || !found.AutoQueueDiscoveryPending {
		t.Fatalf("persisted discovery = %+v, %v", found, err)
	}
	if failed, err := store.GetBookByASIN(ctx, "WRITE_FAIL"); err != nil || failed != nil {
		t.Fatalf("failed write book = %+v, %v; want absent", failed, err)
	}
	if got, err := store.GetBookByASIN(ctx, stale.ASIN); err != nil || got == nil {
		t.Fatalf("stale book after partial sync = %+v, %v; want preserved", got, err)
	}
}

func TestSyncTracksNonDownloadableUpcomingTitle(t *testing.T) {
	ctx := context.Background()
	service := newTestSyncService(t)
	credentials, err := json.Marshal(syncLicenseTestCredentials(t))
	if err != nil {
		t.Fatal(err)
	}
	account := &database.AudibleAccount{ID: "preorder-account", Marketplace: "us", Credentials: credentials, Enabled: true}
	if err := service.db.CreateAudibleAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	purchaseDate := time.Now().AddDate(0, -2, 0).UTC().Truncate(time.Second)
	releaseDate := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	body, err := json.Marshal(map[string]any{
		"items": []map[string]string{{
			"asin": "B000000074", "title": "Upcoming periodical", "content_type": "periodical",
			"purchase_date": purchaseDate.Format(time.RFC3339), "release_date": releaseDate.Format("2006-01-02"),
		}},
		"total_results": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") != "1" {
			_, _ = w.Write([]byte(`{"items":[],"total_results":1}`))
			return
		}
		_, _ = w.Write(body)
	}))
	defer upstream.Close()
	accounts := NewAccountManager(ctx, service.db, nil)
	service.SetAccountManager(accounts)
	accounts.ClientForAccount(account.ID).SetAPIEndpoint(upstream.URL)

	added, err := service.doAudibleSync(ctx, &database.SyncHistory{})
	if err != nil {
		t.Fatal(err)
	}
	if added != 1 {
		t.Fatalf("sync added %d titles, want 1", added)
	}
	book, err := service.db.GetBookByASIN(ctx, "B000000074")
	if err != nil || book == nil {
		t.Fatalf("tracked preorder = %+v, error %v", book, err)
	}
	if book.Status != database.BookStatusUnavailable || book.PurchaseDate.IsZero() || book.ReleaseDate.IsZero() {
		t.Fatalf("tracked preorder = %+v; want unavailable with purchase and release dates", book)
	}
	owners, err := service.db.GetBookAccountsForASINs(ctx, []string{book.ASIN})
	if err != nil || len(owners[book.ASIN]) != 1 || owners[book.ASIN][0] != account.ID {
		t.Fatalf("tracked preorder owners = %v, error %v", owners[book.ASIN], err)
	}
}

func TestSyncRestoresPreviouslyNonDownloadableLecture(t *testing.T) {
	ctx := context.Background()
	service := newTestSyncService(t)
	stale := database.Book{
		ASIN:              "B000000073",
		Title:             "Great Courses lecture",
		Status:            database.BookStatusUnavailable,
		UnavailableReason: "Not downloadable from Audible (content type: Lecture)",
	}

	if err := service.db.UpsertBook(ctx, &stale); err != nil {
		t.Fatal(err)
	}

	body := `{"items":[{"asin":"B000000073","title":"Great Courses lecture","content_type":"Lecture"}],"total_results":1}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") != "1" {
			_, _ = w.Write([]byte(`{"items":[],"total_results":1}`))
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer upstream.Close()
	client := audible.NewClient(audible.MarketplaceUS)
	client.SetAPIEndpoint(upstream.URL)
	client.SetCredentials(syncLicenseTestCredentials(t))
	service.client = client

	added, err := service.doAudibleSync(ctx, &database.SyncHistory{})
	if err != nil {
		t.Fatal(err)
	}
	if added != 0 {
		t.Fatalf("sync added %d books, want 0 for an existing title", added)
	}

	got, err := service.db.GetBookByASIN(ctx, stale.ASIN)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != database.BookStatusNew || got.UnavailableReason != "" {
		t.Fatalf("lecture status = %q with reason %q, want new with no reason", got.Status, got.UnavailableReason)
	}
}

func TestSyncFailedAccountPreservesExistingBooksAndOwners(t *testing.T) {
	ctx := context.Background()
	service := newTestSyncService(t)
	credentials, err := json.Marshal(syncLicenseTestCredentials(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"account-ok", "account-failed"} {
		account := &database.AudibleAccount{ID: id, DisplayName: id, Marketplace: "us", Credentials: credentials, Enabled: true}
		if err := service.db.CreateAudibleAccount(ctx, account); err != nil {
			t.Fatal(err)
		}
	}
	book := &database.Book{ASIN: "B000000001", Title: "Existing", Status: database.BookStatusNew}
	if err := service.db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	if err := service.db.ReplaceBookAccounts(ctx, book.ASIN, []string{"account-ok", "account-failed"}); err != nil {
		t.Fatal(err)
	}
	missing := &database.Book{ASIN: "B000000002", Title: "Missing", Status: database.BookStatusNew}
	if err := service.db.UpsertBook(ctx, missing); err != nil {
		t.Fatal(err)
	}
	if err := service.db.ReplaceBookAccounts(ctx, missing.ASIN, []string{"account-failed"}); err != nil {
		t.Fatal(err)
	}
	manager := NewAccountManager(ctx, service.db, nil)
	service.SetAccountManager(manager)
	okServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "1" {
			_, _ = w.Write([]byte(`{"items":[],"total_results":1}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"asin":"B000000001","title":"Changed","content_type":"audiobook"}],"total_results":1}`))
	}))
	defer okServer.Close()
	failedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer failedServer.Close()
	manager.ClientForAccount("account-ok").SetAPIEndpoint(okServer.URL)
	manager.ClientForAccount("account-failed").SetAPIEndpoint(failedServer.URL)

	if _, err := service.doAudibleSync(ctx, &database.SyncHistory{}); err == nil {
		t.Fatal("expected incomplete sync error")
	}
	got, err := service.db.GetBookByASIN(ctx, book.ASIN)
	if err != nil || got == nil || got.Title != book.Title {
		t.Fatalf("existing book changed: %+v, error %v", got, err)
	}
	owners, err := service.db.GetBookAccountsForASINs(ctx, []string{book.ASIN})
	if err != nil || len(owners[book.ASIN]) != 2 {
		t.Fatalf("existing owners changed: %v, error %v", owners, err)
	}

	incompleteServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			_, _ = w.Write([]byte(`{"items":[{"asin":"B000000003","title":"Other","content_type":"audiobook"}],"total_results":2}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[],"total_results":2}`))
	}))
	defer incompleteServer.Close()
	manager.ClientForAccount("account-failed").SetAPIEndpoint(incompleteServer.URL)
	if _, err := service.doAudibleSync(ctx, &database.SyncHistory{}); err != nil {
		t.Fatal(err)
	}
	owners, err = service.db.GetBookAccountsForASINs(ctx, []string{book.ASIN, missing.ASIN})
	if err != nil || len(owners[book.ASIN]) != 2 || len(owners[missing.ASIN]) != 1 {
		t.Fatalf("incomplete account lost owners: %v, error %v", owners, err)
	}
	got, err = service.db.GetBookByASIN(ctx, missing.ASIN)
	if err != nil || got == nil {
		t.Fatalf("incomplete account lost book: %+v, error %v", got, err)
	}
}

func TestSyncFetchesBeyondUndercountedTotal(t *testing.T) {
	ctx := context.Background()
	service := newTestSyncService(t)
	missing := &database.Book{ASIN: "B000000002", Title: "Existing", Status: database.BookStatusNew}
	if err := service.db.UpsertBook(ctx, missing); err != nil {
		t.Fatal(err)
	}
	var pages []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		pages = append(pages, page)
		switch page {
		case "1":
			_, _ = w.Write([]byte(`{"items":[{"asin":"B000000001","title":"First","content_type":"audiobook"}],"total_results":1}`))
		case "2":
			_, _ = w.Write([]byte(`{"items":[{"asin":"B000000002","title":"Later","content_type":"audiobook"}],"total_results":1}`))
		default:
			_, _ = w.Write([]byte(`{"items":[],"total_results":1}`))
		}
	}))
	defer upstream.Close()
	client := audible.NewClient(audible.MarketplaceUS)
	client.SetAPIEndpoint(upstream.URL)
	client.SetCredentials(syncLicenseTestCredentials(t))
	service.client = client

	if _, err := service.doAudibleSync(ctx, &database.SyncHistory{}); err != nil {
		t.Fatal(err)
	}
	got, err := service.db.GetBookByASIN(ctx, missing.ASIN)
	if err != nil || got == nil || got.Title != "Later" {
		t.Fatalf("later book = %+v, error %v; want refreshed existing book", got, err)
	}
	if strings.Join(pages, ",") != "1,2,3" {
		t.Fatalf("requested pages = %v, want 1, 2, 3", pages)
	}
}

func TestSyncIncompletePaginationPreservesBooksAndOwners(t *testing.T) {
	for _, secondPage := range []struct {
		name string
		body string
	}{
		{"request failure", ""},
		{"missing identifier", `{"items":[{"title":"Unidentified"}],"total_results":1}`},
		{"changing total", `{"items":[],"total_results":2}`},
		{"repeated pages", `{"items":[{"asin":"B000000001","title":"First"}],"total_results":1}`},
	} {
		t.Run(secondPage.name, func(t *testing.T) {
			ctx := context.Background()
			service := newTestSyncService(t)
			credentials, err := json.Marshal(syncLicenseTestCredentials(t))
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"account-a", "account-b"} {
				if err := service.db.CreateAudibleAccount(ctx, &database.AudibleAccount{ID: id, DisplayName: id, Marketplace: "us", Credentials: credentials, Enabled: true}); err != nil {
					t.Fatal(err)
				}
			}
			book := &database.Book{ASIN: "B000000001", Title: "Existing", Status: database.BookStatusNew}
			if err := service.db.UpsertBook(ctx, book); err != nil {
				t.Fatal(err)
			}
			if err := service.db.ReplaceBookAccounts(ctx, book.ASIN, []string{"account-a", "account-b"}); err != nil {
				t.Fatal(err)
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "1" {
					_, _ = w.Write([]byte(`{"items":[{"asin":"B000000001","title":"Changed","content_type":"audiobook"}],"total_results":1}`))
					return
				}
				if secondPage.body == "" {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(secondPage.body))
			}))
			defer upstream.Close()
			manager := NewAccountManager(ctx, service.db, nil)
			for _, id := range []string{"account-a", "account-b"} {
				manager.ClientForAccount(id).SetAPIEndpoint(upstream.URL)
			}
			service.SetAccountManager(manager)
			if _, err := service.doAudibleSync(ctx, &database.SyncHistory{}); err == nil {
				t.Fatal("expected incomplete pagination error")
			}
			got, err := service.db.GetBookByASIN(ctx, book.ASIN)
			if err != nil || got == nil || got.Title != book.Title {
				t.Fatalf("existing book changed: %+v, error %v", got, err)
			}
			owners, err := service.db.GetBookAccountsForASINs(ctx, []string{book.ASIN})
			if err != nil || len(owners[book.ASIN]) != 2 {
				t.Fatalf("existing owners changed: %v, error %v", owners, err)
			}
		})
	}
}

func TestSyncDoesNotPruneWhenAudibleReturnsFewerThanReported(t *testing.T) {
	ctx := context.Background()
	service := newTestSyncService(t)
	missing := &database.Book{ASIN: "B000000002", Title: "Existing", Status: database.BookStatusNew}
	if err := service.db.UpsertBook(ctx, missing); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			_, _ = w.Write([]byte(`{"items":[{"asin":"B000000001","title":"Returned","content_type":"audiobook"}],"total_results":2}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[],"total_results":2}`))
	}))
	defer upstream.Close()
	client := audible.NewClient(audible.MarketplaceUS)
	client.SetAPIEndpoint(upstream.URL)
	client.SetCredentials(syncLicenseTestCredentials(t))
	service.client = client

	if _, err := service.doAudibleSync(ctx, &database.SyncHistory{}); err != nil {
		t.Fatal(err)
	}
	got, err := service.db.GetBookByASIN(ctx, missing.ASIN)
	if err != nil || got == nil {
		t.Fatalf("book missing from incomplete response was pruned: %+v, error %v", got, err)
	}
}
