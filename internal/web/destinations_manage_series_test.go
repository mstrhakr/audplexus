package web

import (
	"bytes"
	"context"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/mstrhakr/audplexus/internal/database"
)

// The manage_series checkbox: a new destination defaults to on, an
// unchecked box (marker sent, box absent) turns it off, and a form without
// the marker (ABS, older clients) keeps the saved value on edit.
func TestDestinationManageSeriesForm(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newWebTestDB(t)
	s := &Server{db: db}

	r := gin.New()
	r.SetHTMLTemplate(template.Must(template.New("destination_form_body").Parse("ok")))
	r.POST("/destinations", s.handleDestinationsCreate)
	r.POST("/destinations/:id", s.handleDestinationUpdate)

	post := func(path string, form url.Values) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code >= 400 {
			t.Fatalf("POST %s: status %d: %s", path, w.Code, w.Body.String())
		}
	}
	base := func() url.Values {
		return url.Values{"type": {"emby"}, "url": {"http://emby.lan"}, "api_key": {"k"}, "library_id": {"lib"}}
	}
	manageSeries := func() bool {
		t.Helper()
		rows, err := db.ListLibraryDestinations(context.Background())
		if err != nil || len(rows) != 1 {
			t.Fatalf("ListLibraryDestinations: %v (%d rows)", err, len(rows))
		}
		return rows[0].ManageSeries
	}

	post("/destinations", base())
	if !manageSeries() {
		t.Fatal("new destination without the field should default to ManageSeries=true")
	}
	rows, _ := db.ListLibraryDestinations(context.Background())
	editPath := "/destinations/" + rows[0].ID

	unchecked := base()
	unchecked.Set("manage_series_sent", "1")
	post(editPath, unchecked)
	if manageSeries() {
		t.Fatal("unchecked box should set ManageSeries=false")
	}

	post(editPath, base())
	if manageSeries() {
		t.Fatal("edit without the marker should keep the saved value")
	}

	checked := base()
	checked.Set("manage_series_sent", "1")
	checked.Set("manage_series", "true")
	post(editPath, checked)
	if !manageSeries() {
		t.Fatal("checked box should set ManageSeries=true")
	}
}

func TestDestinationFormRendersManageSeries(t *testing.T) {
	s := &Server{router: gin.New()}
	s.setupTemplates()
	tmpl := s.router.HTMLRender.(*multiRender).templates["destination_form_body"]
	render := func(data gin.H) string {
		t.Helper()
		var out bytes.Buffer
		if err := tmpl.ExecuteTemplate(&out, "destination_form_body", data); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	checkedBox := regexp.MustCompile(`name="manage_series"[^>]*checked`)

	create := render(gin.H{"DestType": "emby", "DestTypeLabel": "Emby"})
	if !checkedBox.MatchString(create) || !strings.Contains(create, `name="manage_series_sent"`) {
		t.Fatal("create form should render a checked manage_series box with its marker")
	}
	off := &database.LibraryDestination{ID: "d1", Type: database.LibraryDestinationTypeEmby, ManageSeries: false}
	edit := render(gin.H{"DestType": "emby", "DestTypeLabel": "Emby", "Dest": off})
	if !strings.Contains(edit, `name="manage_series"`) || checkedBox.MatchString(edit) {
		t.Fatal("edit form should render an unchecked box for ManageSeries=false")
	}
	if abs := render(gin.H{"DestType": "abs", "DestTypeLabel": "Audiobookshelf"}); strings.Contains(abs, "manage_series") {
		t.Fatal("ABS form should not offer the series setting")
	}
}
