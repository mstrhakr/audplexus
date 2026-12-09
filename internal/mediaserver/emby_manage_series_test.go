package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mstrhakr/audplexus/internal/database"
)

// fakeEmby is a minimal Emby server: one audiobook ("item1"), one admin
// user, no existing BoxSets. It records every request so tests can check
// which writes were made.
type fakeEmby struct {
	mu   sync.Mutex
	reqs []string // "METHOD /path"
}

func (f *fakeEmby) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r.Method+" "+r.URL.Path)
	f.mu.Unlock()

	q := r.URL.Query()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/emby/Items" && q.Get("Path") != "":
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]string{{"Id": "folder1", "Name": "Book One", "Path": q.Get("Path")}}})
	case r.Method == http.MethodGet && r.URL.Path == "/emby/Items" && q.Get("IncludeItemTypes") == "MusicAlbum":
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]string{{"Id": "item1", "Name": "Book One"}}, "TotalRecordCount": 1})
	case r.Method == http.MethodGet && r.URL.Path == "/emby/Items":
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
	case r.Method == http.MethodGet && r.URL.Path == "/emby/Users":
		_, _ = w.Write([]byte(`[{"Id":"admin","Policy":{"IsAdministrator":true}}]`))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/emby/Users/"):
		_, _ = w.Write([]byte(`{"Id":"item1","Name":"Book One"}`))
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Images"):
		_, _ = w.Write([]byte(`[]`))
	case r.Method == http.MethodGet && r.URL.Path == "/cover.jpg":
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte{0xff, 0xd8, 0xff, 0xd9})
	case r.Method == http.MethodPost && r.URL.Path == "/emby/Collections":
		_, _ = w.Write([]byte(`{"Id":"box1"}`))
	case r.Method == http.MethodPost:
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

// seriesWrites returns the recorded requests that change series state in
// Emby: BoxSet create/add, item tag writes, and image uploads.
func (f *fakeEmby) seriesWrites() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.reqs {
		method, path, _ := strings.Cut(r, " ")
		if method != http.MethodPost {
			continue
		}
		if strings.HasPrefix(path, "/emby/Collections") ||
			path == "/emby/Items/item1" ||
			strings.Contains(path, "/Images") {
			out = append(out, r)
		}
	}
	return out
}

func newEmbySeriesTest(t *testing.T, manageSeries bool) (*EmbyBackend, *fakeEmby, *database.SQLiteDB, *database.LibraryDestination, string) {
	t.Helper()
	fake := &fakeEmby{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	db, err := database.NewSQLite(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	ctx := context.Background()
	dest := &database.LibraryDestination{
		ID: "emby-1", DisplayName: "Emby", Type: database.LibraryDestinationTypeEmby,
		Enabled: true, ManageSeries: manageSeries,
		URL: srv.URL, APIKey: "k", LibraryID: "lib1",
		DestinationPath: "/data/audiobooks",
	}
	if err := db.CreateLibraryDestination(ctx, dest); err != nil {
		t.Fatalf("CreateLibraryDestination: %v", err)
	}
	book := &database.Book{
		ASIN: "B000000001", Title: "Book One", Author: "Author",
		Series: "Saga", SeriesPosition: "1", CoverURL: srv.URL + "/cover.jpg",
		Status: database.BookStatusComplete,
	}
	if err := db.UpsertBook(ctx, book); err != nil {
		t.Fatalf("UpsertBook: %v", err)
	}

	backend := NewEmby(db, nil, "/audiobooks").WithDestination(dest)
	return backend, fake, db, dest, "/audiobooks/Author/Book One/Book One.m4b"
}

func TestEmbyReconcileManageSeries(t *testing.T) {
	for _, manage := range []bool{true, false} {
		backend, fake, _, _, _ := newEmbySeriesTest(t, manage)
		if err := backend.ReconcileLibrary(context.Background(), nil); err != nil {
			t.Fatalf("manage=%v: ReconcileLibrary: %v", manage, err)
		}
		writes := fake.seriesWrites()
		if manage {
			joined := strings.Join(writes, "\n")
			for _, want := range []string{"POST /emby/Collections", "POST /emby/Items/item1", "/Images/Primary"} {
				if !strings.Contains(joined, want) {
					t.Errorf("manage=true: expected a %q request, got %v", want, writes)
				}
			}
		}
		if !manage && len(writes) != 0 {
			t.Errorf("manage=false: expected no series writes, got %v", writes)
		}
	}
}

func TestEmbyReconcileManageSeriesOffStillMatchesItems(t *testing.T) {
	backend, _, db, dest, _ := newEmbySeriesTest(t, false)
	if err := backend.ReconcileLibrary(context.Background(), nil); err != nil {
		t.Fatalf("ReconcileLibrary: %v", err)
	}
	rows, err := db.ListBookDestinationsBy(context.Background(), dest.ID, nil)
	if err != nil {
		t.Fatalf("ListBookDestinationsBy: %v", err)
	}
	if len(rows) != 1 || rows[0].ServerItemID != "item1" {
		t.Fatalf("expected book matched to item1, got %+v", rows)
	}
}

func TestEmbyOnBookOrganizedManageSeries(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for Emby's indexing delay")
	}
	for _, manage := range []bool{true, false} {
		t.Run(map[bool]string{true: "on", false: "off"}[manage], func(t *testing.T) {
			t.Parallel()
			backend, fake, _, _, localPath := newEmbySeriesTest(t, manage)
			outcomes := backend.OnBookOrganized(context.Background(), OrganizedBook{
				Title: "Book One", Series: "Saga", LocalPath: localPath,
			})
			byOp := map[string]Outcome{}
			for _, o := range outcomes {
				byOp[o.Operation] = o
			}
			if byOp[OpScanTrigger].Status != OutcomeSucceeded || byOp[OpItemMatch].Status != OutcomeSucceeded {
				t.Fatalf("scan/match should succeed either way, got %+v", outcomes)
			}
			writes := fake.seriesWrites()
			if manage {
				if len(writes) == 0 || byOp[OpSeriesGrouping].Status != OutcomeSucceeded || byOp[OpFranchiseTag].Status != OutcomeSucceeded {
					t.Errorf("manage=true: want grouping+tag writes, got writes=%v outcomes=%+v", writes, outcomes)
				}
				return
			}
			if len(writes) != 0 {
				t.Errorf("manage=false: expected no series writes, got %v", writes)
			}
			for _, op := range []string{OpSeriesGrouping, OpFranchiseTag} {
				if byOp[op].Status != OutcomeSkippedExisting {
					t.Errorf("manage=false: %s status = %q, want %q", op, byOp[op].Status, OutcomeSkippedExisting)
				}
			}
		})
	}
}
