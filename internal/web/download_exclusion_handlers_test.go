package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mstrhakr/audplexus/internal/database"
	"github.com/mstrhakr/audplexus/internal/library"
	"golang.org/x/net/html"
)

type restoreSettingErrorDB struct{ database.Database }

type restoreDisconnectDB struct {
	database.Database
	cancel context.CancelFunc
	once   sync.Once
	mu     sync.Mutex
	loads  map[int64]int
}

func (db *restoreDisconnectDB) GetBook(ctx context.Context, id int64) (*database.Book, error) {
	db.once.Do(db.cancel)
	db.mu.Lock()
	db.loads[id]++
	db.mu.Unlock()
	return db.Database.GetBook(ctx, id)
}

func TestExclusionPreviewIncludesOnlySelectedActiveConversions(t *testing.T) {
	preview := &database.ExclusionPreview{
		Active: []string{"Already active"}, ActiveBookIDs: []int64{1},
	}
	addActiveConversions(preview, []int64{1, 2, 3}, []library.PipelineStateItem{
		{BookID: 1, ASIN: "ONE", Title: "Already active", Stage: "converting"},
		{BookID: 2, ASIN: "TWO", Title: "Converting", Stage: "converting"},
		{BookID: 3, ASIN: "THREE", Stage: "converting"},
		{BookID: 4, ASIN: "FOUR", Title: "Not selected", Stage: "converting"},
		{BookID: 3, ASIN: "THREE", Title: "Duplicate", Stage: "converting"},
		{BookID: 5, ASIN: "FIVE", Stage: "moving"},
	})
	if got := strings.Join(preview.Active, ","); got != "Already active,Converting,THREE" {
		t.Fatalf("active preview = %q", got)
	}
}

func (db restoreSettingErrorDB) GetSetting(ctx context.Context, key string) (string, error) {
	if key == library.SettingKeyAutoQueueNewBooks {
		return "", errors.New("setting unavailable")
	}
	return db.Database.GetSetting(ctx, key)
}

func TestExclusionAllMatchingAndRestore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newWebTestDB(t)
	ctx := context.Background()
	var matching []*database.Book
	for i := 0; i < 55; i++ {
		book := &database.Book{ASIN: fmt.Sprintf("MATCH%06d", i), Title: "Matching", Status: database.BookStatusNew}
		if err := db.UpsertBook(ctx, book); err != nil {
			t.Fatal(err)
		}

		matching = append(matching, book)
	}
	other := &database.Book{ASIN: "OTHER", Title: "Other", Status: database.BookStatusNew}
	if err := db.UpsertBook(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := db.EnqueueDownload(ctx, &database.DownloadQueue{BookID: matching[0].ID, ASIN: matching[0].ASIN}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBookStatus(ctx, matching[0].ID, database.BookStatusQueued); err != nil {
		t.Fatal(err)
	}
	server := &Server{db: db}
	router := gin.New()
	server.router = router
	server.setupTemplates()
	router.GET("/library", server.handleLibrary)
	router.POST("/prepare", server.handlePrepareDownloadExclusion)
	router.POST("/finish", server.handleFinishDownloadExclusion)
	router.POST("/restore", server.handleRestoreAutomaticDownloads)
	post := func(path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	rec := post("/prepare?search=Matching", exclusionSelection{AllMatching: true})
	if rec.Code != http.StatusOK {
		t.Fatalf("prepare = %d: %s", rec.Code, rec.Body.String())
	}
	var response struct {
		Token   string                    `json:"token"`
		Preview database.ExclusionPreview `json:"preview"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Preview.Selected != 55 || response.Preview.Waiting != 1 {
		t.Fatalf("preview = %+v", response.Preview)
	}
	if item, err := db.GetNextPendingDownload(ctx); err != nil || item != nil {
		t.Fatalf("held download claimed: %+v, %v", item, err)
	}
	rec = post("/finish", map[string]any{"token": response.Token, "apply": true, "remove_waiting": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("finish = %d: %s", rec.Code, rec.Body.String())
	}
	for _, book := range matching {
		got, err := db.GetBook(ctx, book.ID)
		if err != nil || !got.ExcludeAutoDownload {
			t.Fatalf("matching book = %+v, %v", got, err)
		}
	}
	got, err := db.GetBook(ctx, other.ID)
	if err != nil || got.ExcludeAutoDownload {
		t.Fatalf("other book = %+v, %v", got, err)
	}
	page := httptest.NewRecorder()
	router.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/library?excluded=yes", nil))
	if page.Code != http.StatusOK {
		t.Fatalf("library = %d: %s", page.Code, page.Body.String())
	}
	for _, want := range []string{"Select all 55 matching books", "Excluded from auto-download", "Queue Missing (1)", "excluded=yes"} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("library missing %q", want)
		}
	}
	rec = post("/restore?search=Matching&excluded=yes", exclusionSelection{AllMatching: true})
	if rec.Code != http.StatusOK {
		t.Fatalf("restore = %d: %s", rec.Code, rec.Body.String())
	}
	got, err = db.GetBook(ctx, matching[0].ID)
	if err != nil || got.ExcludeAutoDownload || got.Status != database.BookStatusNew {
		t.Fatalf("restored book = %+v, %v", got, err)
	}
}

func TestRestoreQueuesOnlyPreviouslyExcludedBooksWhenAutoQueueEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("auto_queue=%v", enabled), func(t *testing.T) {
			db := newWebTestDB(t)
			ctx := context.Background()
			excluded := &database.Book{ASIN: "RESTORE_EXCLUDED", Title: "Excluded", Status: database.BookStatusNew}
			included := &database.Book{ASIN: "RESTORE_INCLUDED", Title: "Included", Status: database.BookStatusNew}
			for _, book := range []*database.Book{excluded, included} {
				if err := db.UpsertBook(ctx, book); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.PrepareDownloadExclusion(ctx, []int64{excluded.ID}, "restore", time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			if _, err := db.FinishDownloadExclusion(ctx, "restore", true, false); err != nil {
				t.Fatal(err)
			}
			if err := db.SetSetting(ctx, library.SettingKeyAutoQueueNewBooks, fmt.Sprint(enabled)); err != nil {
				t.Fatal(err)
			}
			manager := library.NewDownloadManager(db, nil, nil, nil, nil, "", t.TempDir(), "", false, 1, 1, 1, nil, nil)
			server := &Server{db: db, downloads: manager}
			router := gin.New()
			router.POST("/restore", server.handleRestoreAutomaticDownloads)
			body := fmt.Sprintf(`{"ids":[%d,%d]}`, excluded.ID, included.ID)
			req := httptest.NewRequest(http.MethodPost, "/restore", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("restore = %d: %s", rec.Code, rec.Body.String())
			}
			items, err := db.ListDownloads(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if enabled && (len(items) != 1 || items[0].BookID != excluded.ID) {
				t.Fatalf("queued items = %+v, want only restored book", items)
			}
			if !enabled && len(items) != 0 {
				t.Fatalf("queued items with auto-queue disabled = %+v", items)
			}
		})
	}
}

func TestRestoreDoesNotReconcileProcessingBook(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newWebTestDB(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "in-progress.m4b")
	if err := os.WriteFile(path, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	book := &database.Book{ASIN: "RESTORE_PROCESSING", Title: "Processing", Status: database.BookStatusProcessing, FilePath: path}
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "restore-processing", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "restore-processing", true, false); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, library.SettingKeyAutoQueueNewBooks, "true"); err != nil {
		t.Fatal(err)
	}
	manager := library.NewDownloadManager(db, nil, nil, nil, nil, "", t.TempDir(), "", false, 1, 1, 1, nil, nil)
	server := &Server{db: db, downloads: manager}
	router := gin.New()
	router.POST("/restore", server.handleRestoreAutomaticDownloads)
	req := httptest.NewRequest(http.MethodPost, "/restore", strings.NewReader(fmt.Sprintf(`{"ids":[%d]}`, book.ID)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore = %d: %s", rec.Code, rec.Body.String())
	}
	got, err := db.GetBook(ctx, book.ID)
	if err != nil || got.Status != database.BookStatusProcessing || got.ExcludeAutoDownload {
		t.Fatalf("restored processing book = %+v, %v", got, err)
	}
}

func TestRestoreContinuesQueueingAfterClientDisconnects(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newWebTestDB(t)
	ctx := context.Background()
	var ids []int64
	for i := 0; i < 9; i++ {
		book := &database.Book{ASIN: fmt.Sprintf("DISCONNECT_%d", i), Title: "Restored", Status: database.BookStatusNew}
		if err := db.UpsertBook(ctx, book); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, book.ID)
	}
	if _, err := db.PrepareDownloadExclusion(ctx, ids, "disconnect-restore", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "disconnect-restore", true, false); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, library.SettingKeyAutoQueueNewBooks, "true"); err != nil {
		t.Fatal(err)
	}
	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	wrapped := &restoreDisconnectDB{Database: db, cancel: cancel, loads: make(map[int64]int)}
	manager := library.NewDownloadManager(wrapped, nil, nil, nil, nil, "", t.TempDir(), "", false, 1, 1, 1, nil, nil)
	server := &Server{db: wrapped, downloads: manager}
	router := gin.New()
	router.POST("/restore", server.handleRestoreAutomaticDownloads)
	body, err := json.Marshal(exclusionSelection{IDs: ids})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/restore", bytes.NewReader(body)).WithContext(requestCtx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if requestCtx.Err() == nil || rec.Code != http.StatusOK {
		t.Fatalf("restore after disconnect = %d: %s, context = %v", rec.Code, rec.Body.String(), requestCtx.Err())
	}
	items, err := db.ListDownloads(ctx, nil)
	if err != nil || len(items) != len(ids) {
		t.Fatalf("queued downloads = %d, want %d: %v", len(items), len(ids), err)
	}
	for _, id := range ids {
		if wrapped.loads[id] != 1 {
			t.Fatalf("book %d loaded %d times, want once", id, wrapped.loads[id])
		}
	}
}

func TestRestoreReportsQueueFailuresAfterInclusion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newWebTestDB(t)
	ctx := context.Background()
	book := &database.Book{ASIN: "RESTORE_FAILURE", Title: "Failure", Status: database.BookStatusNew}
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "restore-failure", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "restore-failure", true, false); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, library.SettingKeyAutoQueueNewBooks, "true"); err != nil {
		t.Fatal(err)
	}
	server := &Server{db: db}
	router := gin.New()
	router.POST("/restore", server.handleRestoreAutomaticDownloads)
	req := httptest.NewRequest(http.MethodPost, "/restore", strings.NewReader(fmt.Sprintf(`{"ids":[%d]}`, book.ID)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"restored":1`) {
		t.Fatalf("restore = %d: %s", rec.Code, rec.Body.String())
	}
	got, err := db.GetBook(ctx, book.ID)
	if err != nil || got.ExcludeAutoDownload {
		t.Fatalf("book not included after queue failure: %+v, %v", got, err)
	}
}

func TestRestoreReportsSettingFailureAfterInclusion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newWebTestDB(t)
	ctx := context.Background()
	book := &database.Book{ASIN: "RESTORE_SETTING_FAILURE", Title: "Failure", Status: database.BookStatusNew}
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "restore-setting", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishDownloadExclusion(ctx, "restore-setting", true, false); err != nil {
		t.Fatal(err)
	}
	server := &Server{db: restoreSettingErrorDB{db}}
	router := gin.New()
	router.POST("/restore", server.handleRestoreAutomaticDownloads)
	req := httptest.NewRequest(http.MethodPost, "/restore", strings.NewReader(fmt.Sprintf(`{"ids":[%d]}`, book.ID)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"restored":1`) {
		t.Fatalf("restore = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestLibraryRendersCanonicalFiltersAndMobilePageSelector(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newWebTestDB(t)
	server := &Server{db: db}
	router := gin.New()
	server.router = router
	server.setupTemplates()
	router.GET("/library", server.handleLibrary)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/library?status=processing&account=missing&presence_old=out&page=2", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("library = %d: %s", rec.Code, rec.Body.String())
	}
	root, err := html.Parse(strings.NewReader(rec.Body.String()))
	if err != nil {
		t.Fatal(err)
	}
	var selectedStatus, accountFilter, presenceFilter, clearAccount, clearPresence, toolbarSelector bool
	var filterQuery, page string
	var walk func(*html.Node, bool, string)
	walk = func(node *html.Node, inTable bool, selectName string) {
		inTable = inTable || node.Type == html.ElementNode && node.Data == "table"
		attrs := map[string]string{}
		for _, attr := range node.Attr {
			attrs[attr.Key] = attr.Val
		}
		if node.Data == "option" && attrs["value"] == "processing" {
			_, selectedStatus = attrs["selected"]
		}
		if node.Data == "select" {
			selectName = attrs["name"]
		}
		if node.Data == "option" {
			_, selected := attrs["selected"]
			accountFilter = accountFilter || selectName == "account" && attrs["value"] == "missing" && selected
			presenceFilter = presenceFilter || selectName == "presence_old" && attrs["value"] == "out" && selected
			clearAccount = clearAccount || selectName == "account" && attrs["value"] == ""
			clearPresence = clearPresence || selectName == "presence_old" && attrs["value"] == ""
		}
		if attrs["id"] == "select-library-page" && !inTable {
			toolbarSelector = true
		}
		if attrs["id"] == "library-selection" {
			filterQuery, page = attrs["data-filter-query"], attrs["data-page"]
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child, inTable, selectName)
		}
	}
	walk(root, false, "")
	query, err := url.ParseQuery(filterQuery)
	if err != nil || query.Get("status") != "processing" || query.Get("account") != "missing" ||
		query.Get("presence_old") != "out" || page != "2" {
		t.Fatalf("canonical filter = %q, page = %q, error = %v", filterQuery, page, err)
	}
	if !selectedStatus || !accountFilter || !presenceFilter || !clearAccount || !clearPresence || !toolbarSelector {
		t.Fatalf("rendered status=%v account=%v presence=%v clearAccount=%v clearPresence=%v toolbar=%v",
			selectedStatus, accountFilter, presenceFilter, clearAccount, clearPresence, toolbarSelector)
	}
}

func TestExclusionAllMatchingRespectsProcessingStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newWebTestDB(t)
	ctx := context.Background()
	processing := &database.Book{ASIN: "FILTER_PROCESSING", Title: "Processing", Status: database.BookStatusProcessing}
	other := &database.Book{ASIN: "FILTER_OTHER", Title: "Other", Status: database.BookStatusDownloading}
	for _, book := range []*database.Book{processing, other} {
		if err := db.UpsertBook(ctx, book); err != nil {
			t.Fatal(err)
		}
	}
	server := &Server{db: db}
	router := gin.New()
	router.POST("/prepare", server.handlePrepareDownloadExclusion)
	router.POST("/finish", server.handleFinishDownloadExclusion)
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	rec := post("/prepare?status=processing", `{"all_matching":true}`)
	var result struct {
		Token   string                    `json:"token"`
		Preview database.ExclusionPreview `json:"preview"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Preview.Selected != 1 {
		t.Fatalf("prepare = %d: %s", rec.Code, rec.Body.String())
	}
	rec = post("/finish", fmt.Sprintf(`{"token":%q,"apply":true}`, result.Token))
	if rec.Code != http.StatusOK {
		t.Fatalf("finish = %d: %s", rec.Code, rec.Body.String())
	}
	got, err := db.GetBook(ctx, processing.ID)
	if err != nil || !got.ExcludeAutoDownload {
		t.Fatalf("processing book = %+v, %v", got, err)
	}
	got, err = db.GetBook(ctx, other.ID)
	if err != nil || got.ExcludeAutoDownload {
		t.Fatalf("other book = %+v, %v", got, err)
	}
}

func TestExclusionActionVisibleWhileBookIsQueuedOrActive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, status := range []database.BookStatus{database.BookStatusQueued, database.BookStatusDownloading, database.BookStatusProcessing} {
		for _, excluded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/excluded=%v", status, excluded), func(t *testing.T) {
				book := database.Book{ID: 1, ASIN: "ACTIVE", Title: "Active book", Status: status, ExcludeAutoDownload: excluded}
				router := gin.New()
				server := &Server{router: router}
				server.setupTemplates()
				router.GET("/row", func(c *gin.Context) {
					c.HTML(http.StatusOK, "library_row.html", gin.H{
						"Book": book, "BookAction": buildLibraryBookActions([]database.Book{book}, false)[book.ID],
					})
				})
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/row", nil))
				root, err := html.Parse(strings.NewReader(rec.Body.String()))
				if err != nil {
					t.Fatal(err)
				}
				action := "exclude-auto-download"
				if excluded {
					action = "restore-auto-download"
				}
				var visible bool
				var walk func(*html.Node, bool)
				walk = func(node *html.Node, hidden bool) {
					var isAction bool
					for _, attr := range node.Attr {
						if attr.Key == "class" {
							for _, class := range strings.Fields(attr.Val) {
								hidden = hidden || class == "is-hidden"
								isAction = isAction || class == action
							}
						}
					}
					visible = visible || (isAction && !hidden)
					for child := node.FirstChild; child != nil; child = child.NextSibling {
						walk(child, hidden)
					}
				}
				walk(root, false)
				if !visible {
					t.Fatalf("%s action is missing or hidden", action)
				}
			})
		}
	}
}

func TestDeleteMediaRespectsAutomaticDownloadExclusion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, excluded := range []bool{false, true} {
		t.Run(fmt.Sprintf("excluded=%v", excluded), func(t *testing.T) {
			db := newWebTestDB(t)
			ctx := context.Background()
			book := &database.Book{ASIN: "DELETE_TEST", Title: "Delete test", Status: database.BookStatusComplete}
			if err := db.UpsertBook(ctx, book); err != nil {
				t.Fatal(err)
			}
			if excluded {
				if _, err := db.PrepareDownloadExclusion(ctx, []int64{book.ID}, "hold", time.Now().Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
				if _, err := db.FinishDownloadExclusion(ctx, "hold", true, false); err != nil {
					t.Fatal(err)
				}
			}

			if err := db.SetSetting(ctx, library.SettingKeyAutoQueueNewBooks, "true"); err != nil {
				t.Fatal(err)
			}
			manager := library.NewDownloadManager(db, nil, nil, nil, nil, "", t.TempDir(), "", false, 1, 1, 1, nil, nil)
			server := &Server{db: db, downloads: manager}
			router := gin.New()
			router.POST("/books/:id/delete-media", server.handleDeleteBookMedia)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/books/%d/delete-media", book.ID), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
			}
			rows, err := db.ListDownloads(ctx, nil)
			wantRows := 1
			if excluded {
				wantRows = 0
			}
			if err != nil || len(rows) != wantRows {
				t.Fatalf("queued rows = %+v, %v", rows, err)
			}
			if strings.Contains(rec.Body.String(), "redownload queued immediately") == excluded {
				t.Fatalf("unexpected response: %s", rec.Body.String())
			}
		})
	}
}
