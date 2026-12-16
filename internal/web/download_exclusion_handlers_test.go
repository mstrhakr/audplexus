package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mstrhakr/audplexus/internal/database"
	"github.com/mstrhakr/audplexus/internal/library"
	"golang.org/x/net/html"
)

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
	for _, want := range []string{"Select all 55 matching books", "Excluded from auto-download", "Queue New (1)", "excluded=yes"} {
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
