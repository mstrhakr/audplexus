package web

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mstrhakr/audplexus/internal/database"
	"github.com/mstrhakr/audplexus/internal/library"
)

func TestDownloadsShowsAccountCooldowns(t *testing.T) {
	s := &Server{router: gin.New()}
	s.setupTemplates()
	until := time.Date(2026, 12, 17, 15, 30, 0, 0, time.UTC)
	data := gin.H{
		"ActiveTab": "waiting", "CompletedWindow": "24h",
		"Active": []database.DownloadQueue{}, "Pending": []database.DownloadQueue{},
		"Complete": []database.DownloadQueue{}, "RecentErrors": []database.DownloadQueue{},
		"AccountCooldowns": []library.AudibleAccountCooldown{
			{Name: "<Account>", Until: &until, Reason: "rate_limit"},
			{Name: "Blocked", Reason: "storage_error"},
		},
	}
	var out bytes.Buffer
	if err := s.router.HTMLRender.(*multiRender).templates["downloads.html"].ExecuteTemplate(&out, "content", data); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"&lt;Account&gt;", "Dec 17, 2026 15:30 UTC", "cooldown state is unavailable"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("downloads page missing %q", want)
		}
	}
}

type dashboardCompletionsDB struct {
	database.StubDB
	rows     []database.DownloadQueue
	failures []database.DownloadQueue
}

func (db *dashboardCompletionsDB) ListDownloads(_ context.Context, status *database.DownloadStatus) ([]database.DownloadQueue, error) {
	if status != nil && *status == database.DownloadStatusFailed {
		return append([]database.DownloadQueue(nil), db.failures...), nil
	}
	if status != nil && *status == database.DownloadStatusComplete {
		return append([]database.DownloadQueue(nil), db.rows...), nil
	}
	return nil, nil
}

func TestDashboardRecentFailures(t *testing.T) {
	base := time.Date(2026, time.May, 14, 0, 0, 0, 0, time.UTC)
	rows := make([]database.DownloadQueue, 0, 13)
	for index := 1; index <= 13; index++ {
		rows = append(rows, database.DownloadQueue{
			ID:        int64(index),
			Priority:  14 - index,
			CreatedAt: base.Add(time.Duration(14-index) * time.Hour),
			UpdatedAt: base.Add(time.Duration(index/2) * time.Hour),
		})
	}
	server := &Server{db: &dashboardCompletionsDB{failures: rows}}
	data := server.getDashboardDownloadsData(context.Background(), "")
	if got := data["FailedDL"].(int); got != len(rows) {
		t.Fatalf("got %d total failures, want %d", got, len(rows))
	}
	got := data["FailedDownloads"].([]database.DownloadQueue)
	if len(got) != 10 {
		t.Fatalf("got %d recent failures, want 10", len(got))
	}
	for index, row := range got {
		if want := int64(13 - index); row.ID != want {
			t.Errorf("failure %d: got ID %d, want %d", index, row.ID, want)
		}
	}
}

func TestDashboardRecentCompletions(t *testing.T) {
	base := time.Now().Add(-48 * time.Hour)
	rows := make([]database.DownloadQueue, 0, 13)
	for index := 1; index <= 12; index++ {
		completedAt := base.Add(time.Duration(index) * time.Hour)
		rows = append(rows, database.DownloadQueue{
			ID: int64(index), ASIN: "repeated-book", CompletedAt: &completedAt,
			CreatedAt: base, UpdatedAt: base.Add(100 * time.Hour),
		})
	}
	rows = append(rows, database.DownloadQueue{ID: 13, ASIN: "legacy", UpdatedAt: base.Add(13 * time.Hour)})
	server := &Server{db: &dashboardCompletionsDB{rows: rows}}
	data := server.getDashboardDownloadsData(context.Background(), "")
	got := data["DoneDownloads"].([]database.DownloadQueue)
	if len(got) != 10 {
		t.Fatalf("got %d completions, want 10", len(got))
	}
	if got := data["CompleteWindowTotal"]; got != len(rows) {
		t.Fatalf("got window total %v, want %d before the display limit", got, len(rows))
	}
	for index, row := range got {
		if want := int64(13 - index); row.ID != want {
			t.Errorf("completion %d: got ID %d, want %d", index, row.ID, want)
		}
	}
}

func TestDashboardCompletionWindows(t *testing.T) {
	now := time.Now()
	completedAt := func(hours int) *time.Time {
		stamp := now.Add(-time.Duration(hours) * time.Hour)
		return &stamp
	}
	rows := []database.DownloadQueue{
		{ID: 1, CompletedAt: completedAt(45 * 24), UpdatedAt: now},
		{ID: 2, CompletedAt: completedAt(15 * 24), UpdatedAt: now},
		{ID: 3, CompletedAt: completedAt(48), UpdatedAt: now},
		{ID: 4, CompletedAt: completedAt(2), UpdatedAt: now},
		{ID: 5, UpdatedAt: now.Add(-4 * 24 * time.Hour)},
	}
	for _, test := range []struct {
		window     string
		wantWindow string
		wantIDs    []int64
	}{
		{window: "", wantWindow: "7d", wantIDs: []int64{4, 3, 5}},
		{window: "invalid", wantWindow: "7d", wantIDs: []int64{4, 3, 5}},
		{window: "24h", wantWindow: "24h", wantIDs: []int64{4}},
		{window: " 7D ", wantWindow: "7d", wantIDs: []int64{4, 3, 5}},
		{window: "30d", wantWindow: "30d", wantIDs: []int64{4, 3, 5, 2}},
		{window: "all", wantWindow: "all", wantIDs: []int64{4, 3, 5, 2, 1}},
	} {
		t.Run(test.window, func(t *testing.T) {
			server := &Server{db: &dashboardCompletionsDB{rows: rows}}
			data := server.getDashboardDownloadsData(context.Background(), test.window)
			if data["CompletedWindow"] != test.wantWindow {
				t.Fatalf("got window %v, want %s", data["CompletedWindow"], test.wantWindow)
			}
			var gotIDs []int64
			for _, row := range data["DoneDownloads"].([]database.DownloadQueue) {
				gotIDs = append(gotIDs, row.ID)
			}
			if !reflect.DeepEqual(gotIDs, test.wantIDs) {
				t.Fatalf("got IDs %v, want %v", gotIDs, test.wantIDs)
			}
			if data["CompleteWindowTotal"] != len(test.wantIDs) {
				t.Fatalf("got total %v, want %d", data["CompleteWindowTotal"], len(test.wantIDs))
			}
		})
	}
	t.Run("aged out", func(t *testing.T) {
		server := &Server{db: &dashboardCompletionsDB{rows: rows[:2]}}
		data := server.getDashboardDownloadsData(context.Background(), "7d")
		if got := len(data["DoneDownloads"].([]database.DownloadQueue)); got != 0 {
			t.Fatalf("got %d completions, want none in the last seven days", got)
		}
	})
}

// TestPaginationNumbers exercises the compact paginator. The two
// branches that matter are "small total (no ellipsis)" and "large
// total (windowed with ellipsis markers around the current page)".
func TestPaginationNumbers(t *testing.T) {
	tests := []struct {
		name    string
		current int
		total   int
		want    []string
	}{
		{name: "single page", current: 1, total: 1, want: []string{"1"}},
		{name: "exactly 7 — no ellipsis", current: 4, total: 7, want: []string{"1", "2", "3", "4", "5", "6", "7"}},
		{name: "current near start, total > 7", current: 2, total: 10, want: []string{"1", "2", "3", "…", "10"}},
		{name: "current in middle, total > 7", current: 5, total: 10, want: []string{"1", "…", "4", "5", "6", "…", "10"}},
		{name: "current near end, total > 7", current: 9, total: 10, want: []string{"1", "…", "8", "9", "10"}},
		{name: "current = 1 of many", current: 1, total: 12, want: []string{"1", "2", "…", "12"}},
		{name: "current = total of many", current: 12, total: 12, want: []string{"1", "…", "11", "12"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := paginationNumbers(tt.current, tt.total)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("paginationNumbers(%d, %d) = %v, want %v", tt.current, tt.total, got, tt.want)
			}
		})
	}
}

// TestParseCompletedWindow is the URL-input sanitizer for the
// Completed tab on the pipeline page. Any unrecognized value must
// fall through to the 24h default — we don't want a casual click on
// /downloads?completed_window=foo to silently surface all-time
// history.
func TestParseCompletedWindow(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "24h", want: "24h"},
		{in: "7d", want: "7d"},
		{in: "30d", want: "30d"},
		{in: "all", want: "all"},
		{in: "", want: "24h"},
		{in: "  7D  ", want: "7d"}, // case + whitespace tolerant
		{in: "bogus", want: "24h"},
		{in: "1h", want: "24h"}, // unsupported value defaults to 24h
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got := parseCompletedWindow(tt.in)
			if got != tt.want {
				t.Fatalf("parseCompletedWindow(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// TestFilterCompletedByWindow covers the three real windows plus the
// "all" pass-through. We build rows at known times relative to "now"
// so the test isn't time-dependent — each row's CompletedAt is set
// to N hours ago, then asserted against the threshold.
//
// Rows with a nil CompletedAt fall back to UpdatedAt — that branch
// matters for legacy rows from before CompletedAt was written, so
// it's covered explicitly.
func TestFilterCompletedByWindow(t *testing.T) {
	now := time.Now()
	hoursAgo := func(h int) time.Time { return now.Add(time.Duration(-h) * time.Hour) }
	completedAt := func(h int) *time.Time { t := hoursAgo(h); return &t }

	rows := []database.DownloadQueue{
		{ASIN: "recent", CompletedAt: completedAt(1)},         // 1h ago
		{ASIN: "yesterday", CompletedAt: completedAt(23)},     // just under 24h
		{ASIN: "two-days", CompletedAt: completedAt(48)},      // 2 days
		{ASIN: "ten-days", CompletedAt: completedAt(10 * 24)}, // 10 days
		{ASIN: "old", CompletedAt: completedAt(45 * 24)},      // 45 days
		// CompletedAt nil → falls back to UpdatedAt
		{ASIN: "legacy-recent", UpdatedAt: hoursAgo(2)},
	}

	tests := []struct {
		window string
		wantIn []string // ASINs expected to survive the filter
	}{
		{window: "24h", wantIn: []string{"recent", "yesterday", "legacy-recent"}},
		{window: "7d", wantIn: []string{"recent", "yesterday", "two-days", "legacy-recent"}},
		{window: "30d", wantIn: []string{"recent", "yesterday", "two-days", "ten-days", "legacy-recent"}},
		{window: "all", wantIn: []string{"recent", "yesterday", "two-days", "ten-days", "old", "legacy-recent"}},
	}
	for _, tt := range tests {
		t.Run(tt.window, func(t *testing.T) {
			got := filterCompletedByWindow(rows, tt.window)
			gotASINs := make([]string, 0, len(got))
			for _, r := range got {
				gotASINs = append(gotASINs, r.ASIN)
			}
			if !sameStringSet(gotASINs, tt.wantIn) {
				t.Fatalf("window %q: got ASINs %v, want %v", tt.window, gotASINs, tt.wantIn)
			}
		})
	}
}

// TestFirstRunGate covers the path-allowlist + method gate. The four
// app pages should 303 to /setup when the onboarded flag isn't set;
// everything else passes through. POSTs always pass through so the
// wizard's own form submits and the auth callback can land.
func TestFirstRunGate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newWebTestDB(t)
	s := &Server{db: db} // onboarded setting absent → isFirstRun = true

	tests := []struct {
		name         string
		method       string
		path         string
		wantStatus   int
		wantLocation string
	}{
		{name: "GET /", method: http.MethodGet, path: "/", wantStatus: http.StatusSeeOther, wantLocation: "/setup"},
		{name: "GET /library", method: http.MethodGet, path: "/library", wantStatus: http.StatusSeeOther, wantLocation: "/setup"},
		{name: "GET /downloads", method: http.MethodGet, path: "/downloads", wantStatus: http.StatusSeeOther, wantLocation: "/setup"},
		{name: "GET /destinations", method: http.MethodGet, path: "/destinations", wantStatus: http.StatusSeeOther, wantLocation: "/setup"},
		// Pass-through routes — these must remain reachable so users
		// can complete the wizard or escape it to fix things.
		{name: "GET /setup", method: http.MethodGet, path: "/setup", wantStatus: http.StatusOK},
		{name: "GET /settings", method: http.MethodGet, path: "/settings", wantStatus: http.StatusOK},
		{name: "GET /diagnostics", method: http.MethodGet, path: "/diagnostics", wantStatus: http.StatusOK},
		{name: "GET /api/foo", method: http.MethodGet, path: "/api/foo", wantStatus: http.StatusOK},
		{name: "GET /static/whatever", method: http.MethodGet, path: "/static/whatever", wantStatus: http.StatusOK},
		// POSTs to gated paths bypass the gate so wizard forms work.
		{name: "POST /", method: http.MethodPost, path: "/", wantStatus: http.StatusOK},
		{name: "POST /library", method: http.MethodPost, path: "/library", wantStatus: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := gin.New()
			r.Use(s.firstRunGate)
			// Catch-all handler returns 200 so we can tell the gate
			// passed through (vs aborting with a redirect).
			r.Any("/*any", func(c *gin.Context) {
				c.String(http.StatusOK, "ok")
			})

			req := httptest.NewRequest(tt.method, tt.path, nil)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if tt.wantLocation != "" {
				if got := w.Header().Get("Location"); got != tt.wantLocation {
					t.Fatalf("Location = %q, want %q", got, tt.wantLocation)
				}
			}
		})
	}
}

// TestFirstRunGate_OnceOnboarded verifies the gate passes everything
// through after the onboarded flag is set. We set the setting to "1"
// (the value handleSetupFinish writes) and re-issue the GETs that
// would otherwise redirect.
func TestFirstRunGate_OnceOnboarded(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newWebTestDB(t)
	s := &Server{db: db}
	// Flip the in-memory mirror via the same helper handlers use, so
	// firstRunGate's atomic.Bool.Load() returns true. setOnboarded
	// also persists "1" to the DB for symmetry with the real boot path.
	if err := s.setOnboarded(t.Context(), true); err != nil {
		t.Fatalf("setOnboarded() error = %v", err)
	}

	for _, path := range []string{"/", "/library", "/downloads", "/destinations"} {
		t.Run(path, func(t *testing.T) {
			r := gin.New()
			r.Use(s.firstRunGate)
			r.Any("/*any", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

			req := httptest.NewRequest(http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (onboarded should pass through); Location=%q", w.Code, w.Header().Get("Location"))
			}
		})
	}
}

// TestSetOnboarded round-trips the onboarded flag through both the
// in-memory atomic and the DB. Reset+seed cycle mirrors the real
// flow: handleSetupFinish → setOnboarded(true) → firstRunGate stops
// redirecting; handleSetupRestart / handleFactoryReset →
// setOnboarded(false) → firstRunGate resumes redirecting.
func TestSetOnboarded(t *testing.T) {
	db := newWebTestDB(t)
	s := &Server{db: db}

	if s.onboarded.Load() != false {
		t.Fatalf("fresh Server.onboarded = true, want false")
	}

	if err := s.setOnboarded(t.Context(), true); err != nil {
		t.Fatalf("setOnboarded(true): %v", err)
	}
	if !s.onboarded.Load() {
		t.Fatalf("after setOnboarded(true): atomic still false")
	}
	if v, _ := db.GetSetting(t.Context(), settingKeyOnboarded); v != "1" {
		t.Fatalf("DB onboarded = %q, want \"1\"", v)
	}

	if err := s.setOnboarded(t.Context(), false); err != nil {
		t.Fatalf("setOnboarded(false): %v", err)
	}
	if s.onboarded.Load() {
		t.Fatalf("after setOnboarded(false): atomic still true")
	}
	if v, _ := db.GetSetting(t.Context(), settingKeyOnboarded); v != "" {
		t.Fatalf("DB onboarded = %q, want empty string", v)
	}
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	want := make(map[string]int, len(b))
	for _, s := range b {
		want[s]++
	}
	for _, s := range a {
		if want[s] == 0 {
			return false
		}
		want[s]--
	}
	return true
}
