package web

import (
	"bufio"
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/render"
	"github.com/microcosm-cc/bluemonday"
	"github.com/mstrhakr/audplexus/internal/audio"
	"github.com/mstrhakr/audplexus/internal/audnexus"
	"github.com/mstrhakr/audplexus/internal/auth"
	appcrypto "github.com/mstrhakr/audplexus/internal/crypto"
	"github.com/mstrhakr/audplexus/internal/database"
	"github.com/mstrhakr/audplexus/internal/hearthshelf"
	"github.com/mstrhakr/audplexus/internal/library"
	"github.com/mstrhakr/audplexus/internal/logging"
	"github.com/mstrhakr/audplexus/internal/mediaserver"
	"github.com/mstrhakr/audplexus/internal/organizer"
	"github.com/mstrhakr/audplexus/internal/scheduler"
	audible "github.com/mstrhakr/go-audible"
	"github.com/robfig/cron/v3"
)

var webLog = logging.Component("web")
var authLog = logging.Component("auth")
var runtimeVersionStamp = time.Now().UTC().Format("20060102150405")

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/*
var staticFS embed.FS

// Server is the web UI HTTP server.
type Server struct {
	router    *gin.Engine
	db        database.Database
	sync      *library.SyncService
	downloads *library.DownloadManager
	sched     *scheduler.Scheduler
	audnexus  *audnexus.Client
	organizer *organizer.PlexOrganizer
	// audible is the PRIMARY account's client, kept in sync with accounts by
	// refreshPrimaryAudible(). Legacy single-client call sites (health badges,
	// activation bytes, marketplace display) read this; it may be nil before
	// any account is connected, so those sites nil-guard.
	audible  *audible.Client
	accounts *library.AccountManager
	ffmpeg   *audio.FFmpeg
	credPath string
	// credBox encrypts secrets at rest (Audible creds, OIDC client secret).
	// Shared with the AccountManager; same key file (audplexus.key).
	credBox *appcrypto.Box
	// Short-lived cache of HearthShelf-created destination ids - see
	// hearthShelfManaged. Cosmetic data only (drives the card logo).
	//
	// Held as an immutable snapshot behind an atomic pointer: the map is
	// published once and never written again, so concurrent request handlers
	// can read the same instance without a lock. A refresh swaps in a NEW map
	// rather than mutating the live one.
	hsManaged      atomic.Pointer[hsManagedSnapshot]
	port           int
	audiobooksPath string
	downloadsPath  string
	configPath     string
	// startedAt is set at construction and used by the sidebar footer
	// to render uptime ("6d 14h"). Not used for any business logic, so
	// no need to plumb it through; reads from time.Since(s.startedAt).
	startedAt time.Time
	// onboarded mirrors the "onboarded" setting so firstRunGate (which
	// runs on every GET) can answer from memory instead of hitting the
	// DB. Seeded from the DB once in NewServer and flipped whenever
	// handleSetupFinish/Skip/Restart or handleFactoryReset write the
	// underlying setting. atomic.Bool because reads are middleware and
	// writes are spread across a handful of handler goroutines.
	onboarded atomic.Bool
	// authMgr owns Authenticate/Require/CSRF middleware + the login
	// throttle. Wired before firstRunGate so unauth'd visitors hit /login,
	// not /setup.
	authMgr *auth.Manager
	// destItemCountCache caches per-destination LibraryItemCount results
	// (30s TTL) so the dashboard's 12s poll doesn't hammer remote servers.
	// Keyed by destination ID; entries expire independently.
	destItemCountCache struct {
		mu      sync.Mutex
		entries map[string]destCountEntry
	}

	// pendingAuth holds in-flight OAuth state (PKCE verifier + device serial)
	// keyed by account id, so the callback can complete even when the browser
	// returns via a GET redirect from Amazon (wizard flow) that can't carry the
	// values in a POST body. Populated whenever an auth URL is generated.
	pendingAuth struct {
		mu      sync.Mutex
		entries map[string]pendingAuthState
	}
}

type pendingAuthState struct {
	profile      audible.DeviceProfile
	codeVerifier string
	deviceSerial string
}

type destCountEntry struct {
	count     int
	fetchedAt time.Time
	err       error
}

// NewServer creates a new web server with all handlers registered.
func NewServer(
	db database.Database,
	syncSvc *library.SyncService,
	dlMgr *library.DownloadManager,
	sched *scheduler.Scheduler,
	anClient *audnexus.Client,
	org *organizer.PlexOrganizer,
	audibleClient *audible.Client,
	accounts *library.AccountManager,
	ffmpeg *audio.FFmpeg,
	credPath string,
	credBox *appcrypto.Box,
	port int,
	audiobooksPath string,
	downloadsPath string,
	configPath string,
) *Server {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(ginLogger())

	s := &Server{
		router:         router,
		db:             db,
		sync:           syncSvc,
		downloads:      dlMgr,
		sched:          sched,
		audnexus:       anClient,
		organizer:      org,
		audible:        audibleClient,
		accounts:       accounts,
		ffmpeg:         ffmpeg,
		credPath:       credPath,
		credBox:        credBox,
		port:           port,
		audiobooksPath: audiobooksPath,
		downloadsPath:  downloadsPath,
		configPath:     configPath,
		startedAt:      time.Now(),
		authMgr:        auth.NewManager(db),
	}

	// Seed the onboarded flag from the DB once. firstRunGate (which
	// runs on every GET) reads s.onboarded.Load() after this — no per-
	// request DB hit for the flag check.
	if v, err := db.GetSetting(context.Background(), settingKeyOnboarded); err == nil && (v == "true" || v == "1") {
		s.onboarded.Store(true)
	}

	// Point the legacy single-client field at the primary account so the
	// health/marketplace call sites keep working in the multi-account world.
	s.refreshPrimaryAudible()

	// Wire up the media-server sync callbacks. With multi-destination, the
	// Library Scan phase fans out to every enabled destination instead of
	// only running against the active MEDIA_SERVER backend. Falls back to
	// the legacy single-backend path when no destinations are wired
	// (early boot before first-boot synthesis).
	syncSvc.SetPlexSyncCallback(func(ctx context.Context, subFn library.SubPhaseFn) (int, error) {
		// Modern path: fan out to enabled destinations with per-destination progress.
		if dm := dlMgr.Destinations(); dm != nil {
			total, results := dm.TriggerScanAllWithFn(ctx, subFn)
			if len(results) > 0 {
				for _, r := range results {
					errMsg := ""
					if r.Err != nil {
						errMsg = r.Err.Error()
					}
					s.recordDestinationHealth(ctx, r.Destination.ID, r.Err == nil, errMsg)
				}
				webLog.Info().Int("destinations", len(results)).Int("total_items", total).Msg("library scan: fan-out complete")
				return total, nil
			}
		}
		// Legacy fallback — fan-out returned no destinations OR manager
		// isn't wired. This happens for fresh upgrades from v0.2.x where
		// MEDIA_SERVER was never set explicitly (Plex was the silent
		// default). Codex P1 finding.
		backend := dlMgr.MediaServer()
		if backend == nil {
			return 0, fmt.Errorf("no destinations configured")
		}
		if backend.Name() == "plex" {
			return s.plexSyncForSync(ctx)
		}
		return backend.TriggerLibraryScan(ctx)
	})
	syncSvc.SetPlexReconcileCallback(func(ctx context.Context, subFn library.SubPhaseFn, progressFn func(current, total int)) error {
		if dm := dlMgr.Destinations(); dm != nil {
			results := dm.ReconcileAllWithFn(ctx, subFn, progressFn)
			if len(results) > 0 {
				okN, failN := 0, 0
				for _, r := range results {
					errMsg := ""
					if r.Err != nil {
						errMsg = r.Err.Error()
						failN++
					} else {
						okN++
					}
					s.recordDestinationHealth(ctx, r.Destination.ID, r.Err == nil, errMsg)
				}
				webLog.Info().Int("destinations", len(results)).Int("succeeded", okN).Int("failed", failN).Msg("reconcile: fan-out complete")
				if okN == 0 && failN > 0 {
					return fmt.Errorf("all %d destination reconciles failed", failN)
				}
				return nil
			}
		}
		// Legacy fallback (codex P1) — fires when fan-out returned no
		// destinations, e.g. fresh upgrades where MEDIA_SERVER was never
		// set and Plex was the silent default.
		backend := dlMgr.MediaServer()
		if backend == nil {
			return fmt.Errorf("no destinations configured")
		}
		return backend.ReconcileLibrary(ctx, progressFn)
	})

	// Error-handling middleware. Interceptor is OUTERMOST so it wraps
	// c.Writer in a buffer before recovery runs — that way, when recovery
	// catches a panic and renders the styled error page, the page lands in
	// the buffer and the interceptor flushes it on the unwind. If recovery
	// were outermost, the interceptor's buffer swap would happen inside
	// it and the panic-rendered page would be stranded in a buffer that
	// never gets flushed.
	s.router.Use(s.errorPageInterceptor())
	s.router.Use(s.recoveryMiddleware())

	s.setupTemplates()
	s.setupRoutes()

	return s
}

// multiRender implements gin's HTMLRender interface with per-page template sets
// so each page gets its own "content" definition (Go templates only keep the last
// {{define "content"}} when all files are parsed into one set).
type multiRender struct {
	templates map[string]*template.Template
}

func (r *multiRender) Instance(name string, data any) render.Render {
	t, ok := r.templates[name]
	if !ok {
		return render.HTML{Template: template.Must(template.New("error").Parse("template not found: " + name)), Data: data}
	}
	// Full-page templates that include "base"
	if t.Lookup("base") != nil {
		return render.HTML{Template: t, Name: "base", Data: data}
	}
	// Partial/fragment templates (e.g. library_table.html, settings_saved.html)
	return render.HTML{Template: t, Name: name, Data: data}
}

func (s *Server) setupTemplates() {
	htmlPolicy := bluemonday.UGCPolicy()

	funcMap := template.FuncMap{
		"formatDuration": func(seconds int64) string {
			h := seconds / 3600
			m := (seconds % 3600) / 60
			if h > 0 {
				return fmt.Sprintf("%dh %dm", h, m)
			}
			return fmt.Sprintf("%dm", m)
		},
		"formatDate": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.Format("Jan 2, 2006")
		},
		// formatRelative renders a human-friendly "5 minutes ago" /
		// "2 hours ago" / "in 4 hours" string. Returns "" for zero so
		// the template can skip rendering altogether. Bidirectional —
		// past times read "X ago", future times read "in X".
		"formatRelative": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			d := time.Since(t)
			future := d < 0
			if future {
				d = -d
			}
			fmtUnit := func(n int, unit string) string {
				if n == 1 {
					if future {
						return "in 1 " + unit
					}
					return "1 " + unit + " ago"
				}
				if future {
					return fmt.Sprintf("in %d %ss", n, unit)
				}
				return fmt.Sprintf("%d %ss ago", n, unit)
			}
			switch {
			case d < time.Minute:
				if future {
					return "in under a minute"
				}
				return "just now"
			case d < time.Hour:
				return fmtUnit(int(d/time.Minute), "minute")
			case d < 24*time.Hour:
				return fmtUnit(int(d/time.Hour), "hour")
			case d < 7*24*time.Hour:
				days := int(d / (24 * time.Hour))
				if !future && days == 1 {
					return "yesterday"
				}
				if future && days == 1 {
					return "tomorrow"
				}
				return fmtUnit(days, "day")
			default:
				return t.Format("Jan 2, 2006")
			}
		},
		"statusBadge": func(status database.BookStatus) string {
			switch status {
			case database.BookStatusComplete:
				return "badge-success"
			case database.BookStatusFailed:
				return "badge-error"
			case database.BookStatusDownloading, database.BookStatusDecrypting, database.BookStatusProcessing:
				return "badge-warning"
			case database.BookStatusQueued:
				return "badge-info"
			case database.BookStatusUnavailable:
				return "badge-warning"
			default:
				return "badge-neutral"
			}
		},
		"mul": func(a float64, b float64) float64 {
			return a * b
		},
		"pctFloor": func(p float64) int {
			if p <= 0 {
				return 0
			}
			if p >= 1 {
				return 100
			}
			return int(math.Floor(p * 100))
		},
		"add": func(a, b int) int { return a + b },
		"sub": func(a, b int) int { return a - b },
		"deref": func(t *time.Time) time.Time {
			if t == nil {
				return time.Time{}
			}
			return *t
		},
		"safeHTML": func(raw string) template.HTML {
			if strings.TrimSpace(raw) == "" {
				return template.HTML("")
			}
			return template.HTML(htmlPolicy.Sanitize(raw))
		},
		// cleanError is the shared render path for error strings shown in
		// the UI. Strips embedded HTML, collapses whitespace, rewrites
		// common HTTP codes into friendly hints, and truncates. The
		// destinations test path runs errors through this before storage;
		// dashboard fields (failed-download errors, sync errors, cached
		// destination health detail) are raw, so templates pipe through
		// this helper to keep the render uniform.
		"cleanError": cleanErrorForDisplay,
		"hasSuffix":  strings.HasSuffix,
		"coveragePct": func(part, total int) int {
			if total <= 0 {
				return 0
			}
			return int(float64(part) / float64(total) * 100)
		},
		"firstTwo": func(s string) string {
			if len(s) <= 2 {
				return strings.ToUpper(s)
			}
			return strings.ToUpper(s[:2])
		},
		// destLogo maps a destination type key to its static logo URL.
		// `abs` is the internal short code; the file on disk is named
		// audiobookshelf.png so we expand it here. Returns "" for
		// unknown types so the template can fall back to a letter pill.
		"destLogo": func(t string) string {
			switch strings.ToLower(strings.TrimSpace(t)) {
			case "plex":
				return "/static/plex.png"
			case "emby":
				return "/static/emby.png"
			case "jellyfin":
				return "/static/jellyfin.png"
			case "abs", "audiobookshelf":
				return "/static/audiobookshelf.png"
			case "hearthshelf":
				return "/static/hearthshelf.png"
			}
			return ""
		},
		"joinDestinationNames": func(dests []destinationSummaryView) string {
			names := make([]string, 0, len(dests))
			for _, d := range dests {
				names = append(names, d.DisplayName)
			}
			return strings.Join(names, ", ")
		},
		"dict": func(values ...any) (map[string]any, error) {
			if len(values)%2 != 0 {
				return nil, fmt.Errorf("dict expects an even number of args")
			}
			d := make(map[string]any, len(values)/2)
			for i := 0; i < len(values); i += 2 {
				k, ok := values[i].(string)
				if !ok {
					return nil, fmt.Errorf("dict keys must be strings")
				}
				d[k] = values[i+1]
			}
			return d, nil
		},
	}

	// Parse the base layout once as a clonable template
	base := template.Must(template.New("base").Funcs(funcMap).ParseFS(templateFS, "templates/base.html"))

	// Parse all partial/fragment templates that may be referenced by page templates
	partials := []string{"templates/library_table.html", "templates/library_row.html", "templates/book_detail_panel.html", "templates/book_detail_modal.html", "templates/settings_saved.html", "templates/sync_status.html", "templates/dashboard_summary.html", "templates/dashboard_downloads.html", "templates/destinations_new.html", "templates/destinations_form.html", "templates/destinations_delete.html", "templates/destinations_card.html", "templates/reorganize_modal.html", "templates/reorganize_preview.html", "templates/amazon_auth_flow.html", "templates/audible_reconnect.html", "templates/sync_empty_library_warning.html"}
	baseWithPartials := template.Must(template.Must(base.Clone()).ParseFS(templateFS, partials...))

	r := &multiRender{templates: make(map[string]*template.Template)}

	// For each page template, clone base+partials and parse the page on top so
	// each gets its own isolated "content" definition.
	pages, _ := fs.Glob(templateFS, "templates/*.html")
	for _, page := range pages {
		name := page[len("templates/"):] // strip "templates/" prefix
		if name == "base.html" {
			continue
		}
		// Skip partials — they're already included in every page set
		isPartial := false
		for _, p := range partials {
			if page == p {
				isPartial = true
				break
			}
		}
		if isPartial {
			continue
		}
		t, err := template.Must(baseWithPartials.Clone()).ParseFS(templateFS, page)
		if err != nil {
			panic("parse template " + name + ": " + err.Error())
		}
		r.templates[name] = t
	}

	// Also register partials standalone for HTMX fragment responses
	partialSet := template.Must(template.New("partials").Funcs(funcMap).ParseFS(templateFS, partials...))
	for _, p := range partials {
		name := p[len("templates/"):]
		r.templates[name] = partialSet
	}

	// Bare body fragments for the destination modal. New / Edit / Delete
	// all swap into #dest-modal-content via HTMX — the three files
	// each define just an inner *_body block, no page chrome. The
	// multiRender's Instance() path uses the template name as the entry
	// point, so "destination_picker_body" / "destination_form_body" /
	// "destination_delete_body" execute the matching {{define …}} block
	// directly without going through base.
	destModalSet := template.Must(template.Must(template.New("dest_modal").Funcs(funcMap).ParseFS(templateFS, "templates/destinations_new.html", "templates/destinations_form.html", "templates/destinations_delete.html", "templates/destinations_card.html")).Clone())
	r.templates["destination_picker_body"] = destModalSet
	r.templates["destination_form_body"] = destModalSet
	r.templates["destination_delete_body"] = destModalSet
	r.templates["destination_card_body"] = destModalSet

	s.router.HTMLRender = r
}

func (s *Server) setupRoutes() {
	// Serve static files
	staticSub, _ := fs.Sub(staticFS, "static")
	static := s.router.Group("/static")
	static.Use(func(c *gin.Context) {
		path := c.Request.URL.Path
		// Keep logos/cacheable images hot, but force stylesheet/script revalidation
		// so UI changes (like diagnostics styling) show immediately after deploy.
		if strings.HasSuffix(path, ".png") || strings.HasSuffix(path, ".svg") || strings.HasSuffix(path, ".jpg") || strings.HasSuffix(path, ".jpeg") || strings.HasSuffix(path, ".webp") {
			c.Header("Cache-Control", "public, max-age=604800")
		} else {
			c.Header("Cache-Control", "no-cache")
		}
		c.Next()
	})
	static.StaticFS("/", http.FS(staticSub))

	// Browser-friendly CSRF failure page. Wired before the middleware is
	// installed so the very first failed POST already routes through it.
	s.authMgr.OnCSRFFailure = s.handleCSRFFailure

	// Unmatched routes get the shared error page (HTML) for browsers and a
	// JSON 404 for API/XHR callers.
	s.router.NoRoute(s.handleNotFound)

	// Auth pipeline (must run BEFORE firstRunGate — otherwise an
	// unauthenticated visitor to a freshly-upgraded install gets bounced
	// into /setup and can create their own admin account before the legit
	// operator does):
	//   1. CSRF      stamps a token cookie, verifies it on non-GET (skipped for API-key)
	//   2. Authenticate resolves identity, never blocks
	//   3. Require   enforces auth_method/auth_required (exempts /login, /static, ...)
	s.router.Use(s.authMgr.CSRF(csrfExemptPath))
	s.router.Use(s.authMgr.Authenticate())
	s.router.Use(s.authMgr.Require(s.authExemptPath))

	// First-run gate — runs before page handlers and redirects to the
	// setup wizard on fresh installs (no auth + no "onboarded" setting).
	// Settings, diagnostics, the wizard itself, and POST/api routes pass
	// through so users can always escape and re-trigger the wizard.
	s.router.Use(s.firstRunGate)

	// Container/orchestrator probe endpoint. Keep this lightweight and public.
	s.router.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	// Pages
	s.router.GET("/", s.handleDashboard)
	s.router.GET("/library", s.handleLibrary)
	s.router.GET("/library/:id", s.handleBookDetail)
	s.router.GET("/downloads", s.handleDownloads)
	s.router.GET("/settings", s.handleSettings)
	s.router.GET("/diagnostics", s.handleDiagnostics)

	// Setup wizard (5 steps). State is server-driven via ?step= so no JS
	// is needed; "onboarded" setting tracks completion.
	s.router.GET("/setup", s.handleSetupWizard)
	s.router.GET("/setup/restore", s.handleSetupRestorePage)
	s.router.POST("/setup/restore", s.handleDBRestore)
	s.router.POST("/setup/marketplace", s.handleSetupMarketplace)
	s.router.POST("/setup/finish", s.handleSetupFinish)
	s.router.GET("/setup/skip", s.handleSetupSkip)
	s.router.POST("/setup/restart", s.handleSetupRestart)
	// Admin creation lives inside the wizard as a step, not a standalone
	// page. These are just the form submission targets — /setup itself
	// renders the panel. Both must be auth-exempt so the very first
	// visitor can post without already being authenticated.
	s.router.POST("/setup/admin", s.handleSetupAdminPost)
	s.router.GET("/setup/admin/skip", s.handleSetupAdminSkip)

	// App authentication (Sonarr/Radarr-style Forms login + API key).
	// /login, /logout are exempt from Require (see authExemptPath). The
	// Security settings page is gated normally — when auth_method=none it
	// is reachable, when forms it requires an authenticated session.
	s.router.GET("/login", s.handleLoginGet)
	s.router.POST("/login", s.handleLoginPost)
	s.router.POST("/logout", s.handleLogout)
	s.router.POST("/settings/security/auth-method", s.handleSecurityAuthMethod)
	s.router.POST("/settings/security/api-key/rotate", s.handleSecurityAPIKeyRotate)
	s.router.POST("/settings/security/password", s.handleSecurityPassword)
	s.router.POST("/settings/security/sessions/revoke-all", s.handleSecurityRevokeAllSessions)
	s.router.POST("/settings/security/oidc", s.handleSecurityOIDC)

	// OIDC/OAuth login flow (e.g. Authentik). Both GET; the callback validates
	// state from the sealed oidcFlow cookie, so it needs no CSRF token. Both
	// must be auth-exempt (see authExemptPath) so unauthenticated visitors can
	// start and complete the flow.
	s.router.GET("/auth/oidc/login", s.handleOIDCLogin)
	s.router.GET("/auth/oidc/callback", s.handleOIDCCallback)
	// Security lives as a section on the main Settings page. Keep the old
	// /settings/security URL working by bouncing it to the anchor.
	s.router.GET("/settings/security", func(c *gin.Context) {
		c.Redirect(http.StatusMovedPermanently, "/settings#section-security")
	})

	// The form POST targets below render the settings page directly in the
	// POST response, which leaves the browser's address bar on the POST URL.
	// Refreshing then GETs a route that only exists as POST → 404. Bounce
	// those GETs back to the section the form lives in. 303 (not 301) so
	// browsers don't cache the redirect against a future route change.
	settingsGETFallback := func(path, section string) {
		s.router.GET(path, func(c *gin.Context) {
			c.Redirect(http.StatusSeeOther, "/settings#"+section)
		})
	}
	settingsGETFallback("/settings/security/auth-method", "section-security")
	settingsGETFallback("/settings/security/api-key/rotate", "section-security")
	settingsGETFallback("/settings/security/password", "section-security")
	settingsGETFallback("/settings/security/sessions/revoke-all", "section-security")
	settingsGETFallback("/settings/security/oidc", "section-security")

	// Audible OAuth flow — distinct from app auth above. Kept under
	// /auth/* for backwards compatibility with the URL the existing
	// settings page POSTs to.
	s.router.POST("/auth/marketplace", s.handleAudibleMarketplaceSelect)
	s.router.POST("/auth/start", s.handleAuthStart)
	s.router.POST("/auth/callback", s.handleAuthCallback)

	// Multiple Audible accounts. Single-account installs keep using the
	// /auth/* forms above (which target the primary account); these add the
	// management affordances for connecting / re-authing / removing extras.
	s.router.POST("/accounts/add", s.handleAccountAdd)
	s.router.POST("/accounts/remove", s.handleAccountRemove)
	s.router.POST("/accounts/region", s.handleAccountRegion)
	// Refresh-after-POST fallbacks for the Audible forms (same 404 fix as the
	// security section above).
	settingsGETFallback("/auth/marketplace", "section-audible")
	settingsGETFallback("/auth/start", "section-audible")
	settingsGETFallback("/auth/callback", "section-audible")
	settingsGETFallback("/accounts/add", "section-audible")
	settingsGETFallback("/accounts/remove", "section-audible")
	settingsGETFallback("/accounts/region", "section-audible")
	// Legacy /auth/plex/*, /auth/emby/* and /auth/media-server/select removed:
	// the UI surfaces that posted to them (Plex PIN sign-in panel, dedicated
	// Emby panel, Active Media Server radio) are gone in favor of
	// /destinations/* CRUD. Plex sign-in is re-introduced as a per-
	// destination affordance — see /destinations/plex/* below.
	s.router.POST("/settings/tag-profile", s.handleTagProfileSelect)
	settingsGETFallback("/settings/tag-profile", "section-library")

	// Library destinations CRUD (multi-destination model). Modal-only —
	// New / Edit / Delete all open inside the global #dest-modal-content
	// overlay defined in base.html. Every handler returns a bare body
	// partial (no page chrome) that HTMX swaps in, and mutating success
	// fires an HX-Trigger event so the page auto-closes + reloads.
	s.router.GET("/destinations", s.handleDestinations)
	// Add: picker → type-specific form → POST /destinations/create.
	s.router.GET("/destinations/modal", s.handleDestinationsModalPicker)
	s.router.POST("/destinations/modal/form", s.handleDestinationsModalForm)
	s.router.POST("/destinations/create", s.handleDestinationsCreate)
	// Edit: hx-get the form body, POST update.
	s.router.GET("/destinations/:id/edit", s.handleDestinationEditForm)
	s.router.POST("/destinations/:id", s.handleDestinationUpdate)
	// Delete: hx-get the confirm body, POST with confirm=1 to delete.
	// Destructive mutation stays POST-only (RFC 9110 + WCAG); the GET
	// counterpart only renders the confirmation, no state changes.
	s.router.GET("/destinations/:id/delete", s.handleDestinationDeleteModal)
	s.router.POST("/destinations/:id/delete", s.handleDestinationDelete)
	// Test connection + toggle enabled. Both still HTMX-fragment paths.
	s.router.POST("/destinations/test", s.handleDestinationTest)
	s.router.POST("/destinations/:id/test", s.handleDestinationTest)
	s.router.POST("/destinations/:id/toggle", s.handleDestinationToggle)
	// Legacy full-page entry points — old bookmarks and the wizard's
	// "Add destination" link previously navigated here. Redirect to the
	// Destinations page so users land somewhere useful instead of 404.
	s.router.GET("/destinations/new", func(c *gin.Context) {
		c.Redirect(http.StatusMovedPermanently, "/destinations")
	})

	// Discovery / sign-in endpoints — per-destination affordances that
	// auto-populate the form. All HTMX-targeted, all render HTML fragments
	// with role="status" aria-live="polite" for SR parity.
	s.router.POST("/destinations/discover/abs", s.handleDestinationsDiscoverABS)
	s.router.POST("/destinations/discover/emby", s.handleDestinationsDiscoverEmby)
	s.router.POST("/destinations/discover/jellyfin", s.handleDestinationsDiscoverJellyfin)
	// HearthShelf one-click connect (OAuth device grant). Same shape as the Plex
	// PIN flow below: start shows a code, poll waits for the user to approve it.
	s.router.POST("/destinations/hearthshelf/start", s.handleHearthShelfConnectStart)
	s.router.POST("/destinations/hearthshelf/poll", s.handleHearthShelfConnectPoll)
	s.router.POST("/destinations/plex/pin/start", s.handleDestinationsPlexPinStart)
	s.router.POST("/destinations/plex/pin/poll", s.handleDestinationsPlexPinPoll)
	s.router.POST("/destinations/plex/discover/servers", s.handleDestinationsPlexDiscoverServers)
	s.router.POST("/destinations/plex/discover/sections", s.handleDestinationsPlexDiscoverSections)
	// :id variants for the edit form — secrets carry over from the saved
	// row when the form leaves them blank, so the user doesn't have to
	// retype the API key just to discover.
	s.router.POST("/destinations/:id/plex/discover/servers", s.handleDestinationsPlexDiscoverServers)
	s.router.POST("/destinations/:id/plex/discover/sections", s.handleDestinationsPlexDiscoverSections)
	s.router.POST("/destinations/:id/discover/abs", s.handleDestinationsDiscoverABS)
	s.router.POST("/destinations/:id/discover/emby", s.handleDestinationsDiscoverEmby)
	s.router.POST("/destinations/:id/discover/jellyfin", s.handleDestinationsDiscoverJellyfin)

	// API / HTMX endpoints
	api := s.router.Group("/api")
	{
		api.POST("/sync", s.handleSyncTrigger)
		api.POST("/sync/quick", s.handleQuickSyncTrigger)
		api.POST("/sync/full", s.handleFullSyncTrigger)
		api.POST("/sync/retry", s.handleSyncRetry)
		api.POST("/sync/phase/:phase", s.handleRunPhase)
		api.GET("/sync/status", s.handleSyncStatus)
		api.GET("/sync/status.json", s.handleSyncStatusJSON)
		api.GET("/dashboard/summary", s.handleDashboardSummary)
		api.GET("/dashboard/downloads", s.handleDashboardDownloads)
		api.POST("/library/exclusions/prepare", s.handlePrepareDownloadExclusion)
		api.POST("/library/exclusions/finish", s.handleFinishDownloadExclusion)
		api.POST("/library/exclusions/restore", s.handleRestoreAutomaticDownloads)
		api.POST("/downloads/queue-all", s.handleQueueAll)
		api.POST("/downloads/queue/:asin", s.handleQueueBook)
		api.POST("/downloads/cancel/:id", s.handleCancelDownload)
		api.POST("/downloads/cancel-active/:asin", s.handleCancelActiveDownload)
		api.POST("/downloads/cancel-by-asin/:asin", s.handleCancelByASIN)
		api.POST("/downloads/retry/:id", s.handleRetryDownload)
		api.POST("/downloads/retry-all", s.handleRetryAllDownloads)
		api.POST("/downloads/pause", s.handlePauseDownloads)
		api.POST("/downloads/resume", s.handleResumeDownloads)
		api.GET("/downloads/state", s.handleDownloadsState)
		api.GET("/pipeline/state", s.handlePipelineState)

		api.GET("/events", s.handleSSE)
		api.POST("/settings", s.handleSaveSettings)
		api.GET("/library/reorganize/preview", s.handleReorganizePreview)
		api.POST("/library/reorganize", s.handleReorganizeLibrary)
		api.POST("/restart", s.handleRestart)
		api.GET("/settings/db-backup", s.handleDBBackup)
		api.POST("/settings/db-restore", s.handleDBRestore)
		api.POST("/settings/factory-reset", s.handleFactoryReset)

		api.GET("/diagnostics/compare", s.handleDiagnosticsCompare)
		api.POST("/diagnostics/targeted-scan", s.handleDiagnosticsTargetedScan)
		// Per-account ASIN probe — answers "I own this, why isn't it synced?"
		api.GET("/diagnostics/asin/:asin", s.handleDiagnosticsASINProbe)
		// Account inventory reconciliation — live library vs stamped ownership.
		api.GET("/diagnostics/account-inventory", s.handleDiagnosticsAccountInventory)
		api.POST("/diagnostics/library-coverage", s.handleAudibleLibraryCoverageProbe)
		api.POST("/diagnostics/library-coverage-sync", s.handleAudibleLibraryCoverageSync)
		// DS-style ops tab — read-only system state. JSON so the
		// browser can pretty-render in the diagnostics page.
		api.GET("/diagnostics/env", s.handleDiagnosticsEnv)
		api.GET("/diagnostics/destinations", s.handleDiagnosticsDestinations)
		api.GET("/diagnostics/logs/availability", s.handleDiagnosticsLogAvailability)
		api.GET("/diagnostics/logs/stream", s.handleDiagnosticsLogsSSE)
		api.GET("/diagnostics/export", s.handleDiagnosticsExport)
		api.POST("/diagnostics/report-handoff", s.handleDiagnosticsReportHandoff)
		api.POST("/downloads/redownload/:asin", s.handleRedownload)

		// Per-book conversion between m4b and chapter-split mp3.
		api.POST("/books/:id/convert", s.handleConvertBook)
		api.POST("/books/:id/delete-media", s.handleDeleteBookMedia)
		api.POST("/books/:id/resync-metadata", s.handleResyncMetadata)
	}
}

// Start runs the HTTP server (blocking).
func (s *Server) Start() error {
	addr := fmt.Sprintf(":%d", s.port)
	webLog.Info().Str("addr", addr).Msg("starting web server")
	return s.router.Run(addr)
}

// AuthManager exposes the auth manager so the main package can wire its
// background goroutines (e.g. the login throttle GC sweep) to the same
// lifecycle context the rest of the server uses.
func (s *Server) AuthManager() *auth.Manager {
	return s.authMgr
}

// ginLogger returns a gin middleware that logs via our logging package.
func ginLogger() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		latency := time.Since(start)
		path := c.Request.URL.Path
		realIP := c.GetHeader("X-Real-IP")
		if realIP == "" {
			realIP = c.GetHeader("X-Forwarded-For")
		}
		if realIP == "" {
			realIP = c.ClientIP()
		}
		realIP = normalizeClientIPForLog(realIP)

		// /api/events is a long-lived SSE stream; duration mostly reflects
		// connection lifetime rather than handler slowness.
		if path == "/api/events" {
			webLog.Trace().
				Int("status", c.Writer.Status()).
				Str("method", c.Request.Method).
				Str("path", path).
				Str("from", realIP).
				Dur("stream_duration", latency).
				Msg("sse stream closed")
			return
		}

		// Diagnostics logs stream is consumed by the log viewer itself.
		// Suppress per-request access logs to avoid feedback noise.
		if path == "/api/diagnostics/logs/stream" {
			return
		}

		evt := webLog.Debug()
		if latency >= 2*time.Second {
			evt = webLog.Warn()
		}

		evt.
			Int("status", c.Writer.Status()).
			Str("method", c.Request.Method).
			Str("from", realIP).
			Str("path", path).
			Dur("latency", latency).
			// Include proxyied real ip if present, since c.ClientIP() will return the proxy's IP.
			Msg(c.Request.Method + " request from " + realIP + " to " + path)
	}
}

func normalizeClientIPForLog(ip string) string {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return ip
	}

	if i := strings.IndexByte(ip, ','); i >= 0 {
		ip = strings.TrimSpace(ip[:i])
	}

	if host, _, err := net.SplitHostPort(ip); err == nil {
		ip = host
	} else {
		ip = strings.TrimPrefix(ip, "[")
		ip = strings.TrimSuffix(ip, "]")
	}

	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}

	addr = addr.Unmap()
	if addr == netip.IPv6Loopback() {
		return "127.0.0.1"
	}

	return addr.String()
}

// handleDashboard renders the main dashboard page.
func (s *Server) handleDashboard(c *gin.Context) {
	ctx := c.Request.Context()
	_, _ = s.clearStaleFailedDownloads(ctx)
	c.HTML(http.StatusOK, "dashboard.html", s.withSidebar(c, s.getDashboardData(ctx, c.Query("completed_window"))))
}

func (s *Server) getDashboardData(ctx context.Context, window string) gin.H {
	data := s.getDashboardSummaryData(ctx)
	for k, v := range s.getDashboardDownloadsData(ctx, window) {
		data[k] = v
	}
	data["Page"] = "dashboard"
	return data
}

func (s *Server) getDashboardSummaryData(ctx context.Context) gin.H {
	counts := s.libraryStatusCounts(ctx)
	totalBooks := counts["all"]
	availableBooks := counts["available"]
	completeBooks := counts["complete"]
	newBooks := counts["new"]
	coverageBooks := s.coverageDenominator(ctx, counts)

	activeStatus := database.DownloadStatusActive
	activeDownloads, _ := s.db.ListDownloads(ctx, &activeStatus)
	pendingStatus := database.DownloadStatusPending
	pendingDownloads, _ := s.db.ListDownloads(ctx, &pendingStatus)

	failedStatus := database.DownloadStatusFailed
	failedDownloads, _ := s.db.ListDownloads(ctx, &failedStatus)

	lastSync, _ := s.db.GetLastSync(ctx)

	return gin.H{
		"TotalBooks":     totalBooks,
		"AvailableBooks": availableBooks,
		"CompleteBooks":  completeBooks,
		"NewBooks":       newBooks,
		"CoverageBasis":  s.coverageBasis(ctx),
		"ActiveDL":       len(activeDownloads),
		"PendingDL":      len(pendingDownloads),
		"FailedDL":       len(failedDownloads),
		"LastSync":       lastSync,

		// Per-destination summary cards. Replaces the legacy
		// single-active-backend stat cards. Empty slice means "no
		// destinations configured yet" — template shows a CTA.
		// Coverage % uses the selected denominator so it can represent
		// either the full library or only available titles.
		"DestinationSummaries": s.destinationSummaries(ctx, coverageBooks),
	}
}

// mediaServerLabel returns ("plex"|"emby", "Plex"|"Emby"). The first form is
// used in attribute values, the second in user-visible text.
func mediaServerLabel(t mediaserver.Type) (string, string) {
	switch t {
	case mediaserver.TypeEmby:
		return "emby", "Emby"
	default:
		return "plex", "Plex"
	}
}

// destinationSummaryView is the per-destination card rendered on the
// dashboard. Sensitive fields are intentionally absent; only display info.
type destinationSummaryView struct {
	ID          string
	DisplayName string
	Type        string
	TypeLabel   string
	// AddressNote explains the stored URL in words when the raw address would be
	// confusing on its own (a Docker bridge or LAN IP from a HearthShelf
	// connection). Empty for destinations the user typed an address for.
	AddressNote string
	// ViaHearthShelf marks a row created by the HearthShelf connect flow. The
	// row's Type is still `abs` (HearthShelf serves the ABS API and every push
	// path treats it as one) - this only changes how it is LABELLED, so a
	// connection the user made by clicking "HearthShelf" does not come back
	// wearing an Audiobookshelf logo.
	ViaHearthShelf  bool
	Enabled         bool
	ManageSeries    bool
	Configured      bool
	HasCredential   bool // API key for Emby/Jellyfin/ABS, token for Plex
	URL             string
	PlexSectionID   string // plex-only
	LibraryID       string // emby/jellyfin/abs
	AudiobookPath   string
	DestinationPath string
	ItemCount       int
	ItemCountSet    bool
	Coverage        int
	CoverageSet     bool
	CoverageBasis   string // "all" | "available"
	Health          string // "healthy" | "failed" | "never" | "not_configured"
	HealthDetail    string // for failed: shorter human message
	LastError       string
	LastCheckedAt   *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// destinationSummaries computes per-destination summary cards for the
// dashboard. Item counts are cached at 30s TTL per destination so the
// 12s dashboard poll doesn't hammer remote servers.
//
// Per a11y-lead: badges are role="status" so SR users hear destination
// state changes (Healthy → Failed) without per-tick count chatter.
func (s *Server) destinationSummaries(ctx context.Context, libraryTotal int) []destinationSummaryView {
	rows, err := s.db.ListLibraryDestinations(ctx)
	if err != nil {
		webLog.Warn().Err(err).Msg("dashboard: list destinations failed")
		return nil
	}
	if len(rows) == 0 {
		return nil
	}

	basis := s.coverageBasis(ctx)
	out := make([]destinationSummaryView, 0, len(rows))
	for _, r := range rows {
		row := r
		out = append(out, s.buildDestinationSummary(ctx, &row, libraryTotal, basis))
	}
	return out
}

// singleDestinationSummary returns the same view-model the destinations
// page builds for one row. Used by handleDestinationToggle /
// handleDestinationTest to swap a single card after a mutation without
// reloading the whole grid. Returns nil if the destination doesn't
// exist or the lookup fails.
func (s *Server) singleDestinationSummary(ctx context.Context, id string) *destinationSummaryView {
	row, err := s.db.GetLibraryDestination(ctx, id)
	if err != nil || row == nil {
		return nil
	}
	counts := s.libraryStatusCounts(ctx)
	v := s.buildDestinationSummary(ctx, row, s.coverageDenominator(ctx, counts), s.coverageBasis(ctx))
	return &v
}

// buildDestinationSummary is the per-row factory shared by the grid
// builder and the single-row swap path. Probes LibraryItemCount (with
// the 30s cache) only for enabled+configured destinations so toggling
// a disabled row stays cheap.
func (s *Server) buildDestinationSummary(ctx context.Context, row *database.LibraryDestination, libraryTotal int, basis string) destinationSummaryView {
	hasCred := row.APIKey != "" || row.PlexToken != ""
	// Set for rows the HearthShelf connect flow created, so the card can show a
	// HearthShelf logo and label instead of an Audiobookshelf one. Cosmetic only
	// - Type stays `abs` and every push path is unchanged.
	viaHS := false
	// How the address is DESCRIBED, for HearthShelf rows. The stored URL is
	// whatever route actually works - often a Docker bridge or LAN IP, which is
	// correct for routing but meaningless as an identity. A user who connected
	// "Unraid" through app.hearthshelf.com should see that, not 172.17.0.13.
	viaHSDetail := ""
	if row.Type == database.LibraryDestinationTypeABS {
		_, viaHS = s.hearthShelfManaged(ctx)[row.ID]
		if viaHS {
			viaHSDetail = describeHearthShelfAddress(row.URL)
		}
	}
	v := destinationSummaryView{
		ID:              row.ID,
		DisplayName:     row.DisplayName,
		Type:            string(row.Type),
		TypeLabel:       destinationTypeLabel(row.Type),
		ViaHearthShelf:  viaHS,
		AddressNote:     viaHSDetail,
		Enabled:         row.Enabled,
		ManageSeries:    row.ManageSeries,
		Configured:      destinationConfigured(row),
		HasCredential:   hasCred,
		URL:             row.URL,
		PlexSectionID:   row.PlexSectionID,
		LibraryID:       row.LibraryID,
		AudiobookPath:   row.AudiobookPath,
		DestinationPath: row.DestinationPath,
		Health:          summarizeHealth(row),
		LastError:       row.LastHealthCheckErr,
		LastCheckedAt:   row.LastHealthCheckAt,
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
		CoverageBasis:   basis,
	}

	if !v.Enabled || !v.Configured {
		return v
	}

	backend, err := s.buildDestinationBackend(row)
	if err != nil {
		v.HealthDetail = err.Error()
		return v
	}

	count, err := s.getCachedDestinationItemCount(ctx, row.ID, backend)
	if err != nil {
		webLog.Debug().Err(err).Str("destination_id", row.ID).Str("destination_name", row.DisplayName).Msg("dashboard: destination item count failed")
		v.Health = "failed"
		v.HealthDetail = err.Error()
		return v
	}
	v.ItemCount = count
	v.ItemCountSet = true
	if libraryTotal > 0 {
		cov := int(math.Round((float64(count) / float64(libraryTotal)) * 100))
		if cov < 0 {
			cov = 0
		}
		if cov > 100 {
			cov = 100
		}
		v.Coverage = cov
		v.CoverageSet = true
	}
	return v
}

func (s *Server) coverageBasis(ctx context.Context) string {
	basis := s.settingString(ctx, library.SettingKeyCoverageBasis, library.CoverageBasisAll)
	if basis == library.CoverageBasisAvailable {
		return basis
	}
	return library.CoverageBasisAll
}

func (s *Server) coverageDenominator(ctx context.Context, counts map[string]int) int {
	if s.coverageBasis(ctx) == library.CoverageBasisAvailable {
		return counts["available"]
	}
	return counts["all"]
}

// buildDestinationBackend delegates to DestinationManager.BuildBackend
// when the manager is available (multi-destination installs), so the
// type-dispatch lives in exactly one place. Falls back to direct
// construction only when no DownloadManager has been wired up — which
// shouldn't happen in normal operation but keeps server.go boot-safe.
func (s *Server) buildDestinationBackend(row *database.LibraryDestination) (mediaserver.Backend, error) {
	if s.downloads != nil {
		if dm := s.downloads.Destinations(); dm != nil {
			return dm.BuildBackend(row)
		}
	}
	switch row.Type {
	case database.LibraryDestinationTypePlex:
		return mediaserver.NewPlex(s.db, s.audiobooksPath).WithDestination(row), nil
	case database.LibraryDestinationTypeEmby:
		return mediaserver.NewEmby(s.db, s.audnexus, s.audiobooksPath).WithDestination(row), nil
	case database.LibraryDestinationTypeJellyfin:
		return mediaserver.NewJellyfin(s.db, s.audnexus, s.audiobooksPath).WithDestination(row), nil
	case database.LibraryDestinationTypeABS:
		return mediaserver.NewABS(s.db, s.audiobooksPath).WithDestination(row), nil
	}
	return nil, fmt.Errorf("unsupported destination type: %q", row.Type)
}

// getCachedDestinationItemCount caches per-destination LibraryItemCount
// results (30s TTL). Errors are also cached briefly so a failing
// destination doesn't get re-hit on every 12s dashboard poll.
func (s *Server) getCachedDestinationItemCount(ctx context.Context, destID string, backend mediaserver.Backend) (int, error) {
	s.destItemCountCache.mu.Lock()
	if s.destItemCountCache.entries == nil {
		s.destItemCountCache.entries = map[string]destCountEntry{}
	}
	if e, ok := s.destItemCountCache.entries[destID]; ok && time.Since(e.fetchedAt) < 30*time.Second {
		s.destItemCountCache.mu.Unlock()
		return e.count, e.err
	}
	s.destItemCountCache.mu.Unlock()

	lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	items, err := backend.LibraryItemCount(lookupCtx)
	cancel()

	s.destItemCountCache.mu.Lock()
	s.destItemCountCache.entries[destID] = destCountEntry{count: items, fetchedAt: time.Now(), err: err}
	s.destItemCountCache.mu.Unlock()
	return items, err
}

func (s *Server) getDashboardDownloadsData(ctx context.Context, window string) gin.H {
	window = strings.ToLower(strings.TrimSpace(window))
	switch window {
	case "24h", "7d", "30d", "all":
	default:
		window = "7d"
	}
	failedStatus := database.DownloadStatusFailed
	failedDownloads, _ := s.db.ListDownloads(ctx, &failedStatus)
	sort.SliceStable(failedDownloads, func(first, second int) bool {
		if failedDownloads[first].UpdatedAt.Equal(failedDownloads[second].UpdatedAt) {
			return failedDownloads[first].ID > failedDownloads[second].ID
		}
		return failedDownloads[first].UpdatedAt.After(failedDownloads[second].UpdatedAt)
	})
	failedRecent := failedDownloads
	if len(failedRecent) > 10 {
		failedRecent = failedRecent[:10]
	}

	completeStatus := database.DownloadStatusComplete
	completeDownloads, _ := s.db.ListDownloads(ctx, &completeStatus)
	completeDownloads = filterCompletedByWindow(completeDownloads, window)
	completeTotal := len(completeDownloads)
	sort.SliceStable(completeDownloads, func(first, second int) bool {
		firstTime := completeDownloads[first].UpdatedAt
		if completeDownloads[first].CompletedAt != nil {
			firstTime = *completeDownloads[first].CompletedAt
		}
		secondTime := completeDownloads[second].UpdatedAt
		if completeDownloads[second].CompletedAt != nil {
			secondTime = *completeDownloads[second].CompletedAt
		}
		if firstTime.Equal(secondTime) {
			return completeDownloads[first].ID > completeDownloads[second].ID
		}
		return firstTime.After(secondTime)
	})
	if len(completeDownloads) > 10 {
		completeDownloads = completeDownloads[:10]
	}

	rowsForTitles := make([]database.DownloadQueue, 0, len(failedRecent)+len(completeDownloads))
	rowsForTitles = append(rowsForTitles, failedRecent...)
	rowsForTitles = append(rowsForTitles, completeDownloads...)

	return gin.H{
		"FailedDL":            len(failedDownloads),
		"FailedDownloads":     failedRecent,
		"DoneDownloads":       completeDownloads,
		"DownloadTitles":      s.getDownloadTitles(ctx, rowsForTitles),
		"DownloadBookIDs":     s.getDownloadBookIDs(ctx, rowsForTitles),
		"CompletedWindow":     window,
		"CompletedWindowOpts": completedWindowOptions(),
		"CompleteWindowTotal": completeTotal,
	}
}

func (s *Server) getDownloadTitles(ctx context.Context, rows []database.DownloadQueue) map[string]string {
	titles := make(map[string]string)
	for _, row := range rows {
		if _, exists := titles[row.ASIN]; exists {
			continue
		}
		book, err := s.db.GetBookByASIN(ctx, row.ASIN)
		if err != nil || book == nil || book.Title == "" {
			// The matching book row was removed (sync prune, manual delete)
			// but the historical queue entry survives. Show a softened
			// label rather than the raw ASIN, which reads as gibberish.
			titles[row.ASIN] = "Removed: " + row.ASIN
			continue
		}
		titles[row.ASIN] = book.Title
	}
	return titles
}

// getDownloadBookIDs returns ASIN→book-ID for download queue rows whose
// matching book row still exists. Used by the dashboard tables so the
// title/ASIN cells can deep-link to /library/<id>. Rows whose book has
// been pruned simply get no entry (the template falls back to plain text).
func (s *Server) getDownloadBookIDs(ctx context.Context, rows []database.DownloadQueue) map[string]int64 {
	ids := make(map[string]int64)
	for _, row := range rows {
		if _, exists := ids[row.ASIN]; exists {
			continue
		}
		book, err := s.db.GetBookByASIN(ctx, row.ASIN)
		if err != nil || book == nil || book.ID == 0 {
			continue
		}
		ids[row.ASIN] = book.ID
	}
	return ids
}

// handleDashboardSummary renders only the dashboard summary block for HTMX polling.
func (s *Server) handleDashboardSummary(c *gin.Context) {
	ctx := c.Request.Context()
	_, _ = s.clearStaleFailedDownloads(ctx)
	c.HTML(http.StatusOK, "dashboard_summary.html", s.getDashboardSummaryData(ctx))
}

// handleDashboardDownloads renders dashboard done/failed download tables for HTMX polling.
func (s *Server) handleDashboardDownloads(c *gin.Context) {
	ctx := c.Request.Context()
	_, _ = s.clearStaleFailedDownloads(ctx)
	c.HTML(http.StatusOK, "dashboard_downloads.html", s.getDashboardDownloadsData(ctx, c.Query("completed_window")))
}

// handleLibrary renders the library page with search/filter support.
func (s *Server) handleLibrary(c *gin.Context) {
	ctx := c.Request.Context()

	const pageSize = 50

	pageNum := 1
	if v := c.Query("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			pageNum = n
		}
	}

	filter := libraryBookFilter(c.Request.URL.Query())
	filter.Limit = pageSize
	filter.Offset = (pageNum - 1) * pageSize
	statusStr := c.Query("status")
	destFilterState := map[string]string{}
	for key, vals := range c.Request.URL.Query() {
		if !strings.HasPrefix(key, "presence_") || len(vals) == 0 {
			continue
		}
		destID := strings.TrimPrefix(key, "presence_")
		switch vals[0] {
		case "in":
			destFilterState[destID] = "in"
		case "out":
			destFilterState[destID] = "out"
		}
	}

	// Account filter — only meaningful (and only rendered) when more than
	// one Audible account is connected.
	accountFilter := c.Query("account")

	books, total, err := s.db.ListBooks(ctx, filter)
	if err != nil {
		webLog.Error().Err(err).Msg("failed to list books")
		c.HTML(http.StatusInternalServerError, "library.html", gin.H{"Error": "Failed to load library"})
		return
	}

	accountOpts, bookAccounts := s.libraryAccountData(ctx, books)
	accountFilterMissing := accountFilter != ""
	for _, option := range accountOpts {
		if option.ID == accountFilter {
			accountFilterMissing = false
			break
		}
	}
	presenceOpts := s.libraryPresenceFilterOpts(ctx, destFilterState)
	hiddenPresenceFilters := make(map[string]string)
	for id, state := range destFilterState {
		hiddenPresenceFilters[id] = state
	}
	for _, option := range presenceOpts {
		delete(hiddenPresenceFilters, option.ID)
	}

	counts := s.libraryStatusCounts(ctx)
	coverageBasis := s.coverageBasis(ctx)
	newStatus := database.BookStatusNew
	excluded := false
	_, queueableCount, err := s.db.ListBooks(ctx, database.BookFilter{Status: &newStatus, ExcludeAutoDownload: &excluded, Limit: 1})
	if err != nil {
		webLog.Error().Err(err).Msg("failed to count queueable books")
		c.HTML(http.StatusInternalServerError, "library.html", gin.H{"Error": "Failed to load library"})
		return
	}

	totalPages := (total + pageSize - 1) / pageSize
	if totalPages < 1 {
		totalPages = 1
	}
	from := filter.Offset + 1
	to := filter.Offset + len(books)
	if total == 0 {
		from = 0
		to = 0
	}

	filterQuery := c.Request.URL.Query()
	filterQuery.Del("page")
	sortLinks := make(map[string]string, 4)
	for _, column := range []string{"title", "author", "purchase_date", "status"} {
		values := c.Request.URL.Query()
		values.Del("page")
		direction := "asc"
		if filter.SortBy == column && filter.SortDir == "asc" {
			direction = "desc"
		}
		values.Set("sort", column)
		values.Set("dir", direction)
		sortLinks[column] = "/library?" + values.Encode()
	}
	data := gin.H{
		"Books":                 books,
		"Total":                 total,
		"Filter":                filter,
		"Page":                  "library",
		"BookActions":           buildLibraryBookActions(books, s.autoQueueMode(ctx) == library.AutoQueueMissing),
		"BookPresence":          s.computeBookPresence(ctx, books),
		"StatusCounts":          counts,
		"QueueableCount":        queueableCount,
		"ActiveStatus":          statusStr,
		"CoverageBasis":         coverageBasis,
		"PresenceFilters":       presenceOpts,
		"HiddenPresenceFilters": hiddenPresenceFilters,
		"OnDiskFilter":          c.Query("on_disk"),
		"ExclusionFilter":       c.Query("excluded"),
		"AccountFilters":        accountOpts,
		"AccountFilter":         accountFilter,
		"AccountFilterMissing":  accountFilterMissing,
		"BookAccounts":          bookAccounts,
		"PageNum":               pageNum,
		"TotalPages":            totalPages,
		"PageSize":              pageSize,
		"PageFrom":              from,
		"PageTo":                to,
		"PageNums":              paginationNumbers(pageNum, totalPages),
		"FilterQuery":           filterQuery.Encode(),
		"SortLinks":             sortLinks,
	}

	// For HTMX partial requests, render only the table body
	if c.GetHeader("HX-Request") == "true" {
		c.HTML(http.StatusOK, "library_table.html", data)
		return
	}
	c.HTML(http.StatusOK, "library.html", s.withSidebar(c, data))
}

// libraryAccountOption is one row in the Audible-account filter dropdown.
type libraryAccountOption struct {
	ID          string
	DisplayName string
}

// libraryAccountData returns the account filter options plus a per-book map
// of owning-account display names ("Jeremy, Josh") for the current page.
// Both are nil/empty when zero or one account is connected — single-account
// installs keep the exact pre-multi-account UI.
func (s *Server) libraryAccountData(ctx context.Context, books []database.Book) ([]libraryAccountOption, map[int64]string) {
	accounts, err := s.db.ListAudibleAccounts(ctx)
	if err != nil || len(accounts) <= 1 {
		return nil, nil
	}
	opts := make([]libraryAccountOption, 0, len(accounts))
	names := make(map[string]string, len(accounts))
	for i := range accounts {
		a := &accounts[i]
		name := accountDisplayName(a)
		names[a.ID] = name
		opts = append(opts, libraryAccountOption{ID: a.ID, DisplayName: name})
	}

	asins := make([]string, 0, len(books))
	for _, b := range books {
		if b.ASIN != "" {
			asins = append(asins, b.ASIN)
		}
	}
	ownersByASIN, err := s.db.GetBookAccountsForASINs(ctx, asins)
	if err != nil {
		webLog.Warn().Err(err).Msg("failed to resolve book account owners")
		return opts, nil
	}
	out := make(map[int64]string, len(books))
	for _, b := range books {
		ids := ownersByASIN[b.ASIN]
		if len(ids) == 0 {
			continue
		}
		parts := make([]string, 0, len(ids))
		for _, id := range ids {
			if n, ok := names[id]; ok {
				parts = append(parts, n)
			}
		}
		if len(parts) > 0 {
			out[b.ID] = strings.Join(parts, ", ")
		}
	}
	return opts, out
}

// libraryPresenceFilterOption is one row in the per-destination presence
// dropdown — rendered as a <select> in the filter bar.
type libraryPresenceFilterOption struct {
	ID          string
	DisplayName string
	State       string // "" | "in" | "out" — current selection
}

// libraryPresenceFilterOpts returns one option entry per enabled
// library destination, carrying the currently-selected state from the
// URL so the dropdown re-renders with the right option selected after
// an HTMX swap.
func (s *Server) libraryPresenceFilterOpts(ctx context.Context, state map[string]string) []libraryPresenceFilterOption {
	dests, err := s.db.ListLibraryDestinations(ctx)
	if err != nil {
		return nil
	}
	out := make([]libraryPresenceFilterOption, 0, len(dests))
	for _, d := range dests {
		if !d.Enabled {
			continue
		}
		out = append(out, libraryPresenceFilterOption{
			ID:          d.ID,
			DisplayName: d.DisplayName,
			State:       state[d.ID],
		})
	}
	return out
}

// libraryStatusCounts returns the count of books per status bucket used by
// the filter tabs on the library page. We map fine-grained pipeline statuses
// (downloading/decrypting/processing) into the "in_progress" bucket and
// (queued/skipped) into "waiting" to mirror the dashboard mental model.
//
// Drives off a single GROUP BY query — previously did 7 LIMIT-1 counts
// which was 7x what was actually needed.
func (s *Server) libraryStatusCounts(ctx context.Context) map[string]int {
	out := map[string]int{
		"all":         0,
		"available":   0,
		"new":         0,
		"in_progress": 0,
		"waiting":     0,
		"complete":    0,
		"failed":      0,
		"unavailable": 0,
	}

	byStatus, err := s.db.CountBooksByStatus(ctx)
	if err != nil {
		return out
	}
	for st, n := range byStatus {
		out["all"] += n
		switch st {
		case database.BookStatusNew:
			out["new"] += n
		case database.BookStatusComplete:
			out["complete"] += n
		case database.BookStatusFailed:
			out["failed"] += n
		case database.BookStatusQueued:
			out["waiting"] += n
		case database.BookStatusDownloading, database.BookStatusDecrypting, database.BookStatusProcessing:
			out["in_progress"] += n
		case database.BookStatusUnavailable:
			out["unavailable"] += n
		}
		// Other statuses (skipped) contribute to "all" but not to any
		// filter tab; that matches the legacy behaviour where skipped
		// was implicitly counted via the unfiltered total only.
	}
	out["available"] = out["all"] - out["unavailable"]
	if out["available"] < 0 {
		out["available"] = 0
	}
	return out
}

// paginationNumbers returns a compact paginator sequence with ellipsis
// markers. The marker is the literal "…" string, which the template
// renders as a non-clickable span.
func paginationNumbers(current, total int) []string {
	if total <= 7 {
		out := make([]string, 0, total)
		for p := 1; p <= total; p++ {
			out = append(out, strconv.Itoa(p))
		}
		return out
	}
	out := []string{"1"}
	if current > 3 {
		out = append(out, "…")
	}
	start := current - 1
	if start < 2 {
		start = 2
	}
	end := current + 1
	if end > total-1 {
		end = total - 1
	}
	for p := start; p <= end; p++ {
		out = append(out, strconv.Itoa(p))
	}
	if current < total-2 {
		out = append(out, "…")
	}
	out = append(out, strconv.Itoa(total))
	return out
}

type libraryBookAction struct {
	ShowConvert    bool
	ConvertLabel   string
	ConvertFormat  string
	ConvertConfirm string
	ShowCancel     bool
	ShowDelete     bool
	DeleteConfirm  string
}

func buildLibraryBookActions(books []database.Book, autoQueueNew bool) map[int64]libraryBookAction {
	actions := make(map[int64]libraryBookAction, len(books))
	for _, b := range books {
		a := libraryBookAction{}
		statusText := strings.ToLower(strings.TrimSpace(string(b.Status)))
		a.ShowCancel = b.Status == database.BookStatusQueued || b.Status == database.BookStatusDownloading || b.Status == database.BookStatusDecrypting || b.Status == database.BookStatusProcessing || statusText == "converting"
		a.ShowDelete = b.Status == database.BookStatusComplete && strings.TrimSpace(b.FilePath) != ""
		a.DeleteConfirm = buildDeleteMediaConfirm(b.Title, autoQueueNew && !b.ExcludeAutoDownload)

		if b.Status == database.BookStatusComplete {
			if format, label, confirm, ok := conversionActionForPath(b.FilePath); ok {
				a.ShowConvert = true
				a.ConvertFormat = format
				a.ConvertLabel = label
				a.ConvertConfirm = confirm
			}
		}

		actions[b.ID] = a
	}
	return actions
}

func conversionActionForPath(filePath string) (string, string, string, bool) {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return "", "", "", false
	}

	fi, err := os.Stat(filePath)
	if err != nil {
		return "", "", "", false
	}

	if fi.IsDir() {
		if !hasFilesWithExt(filePath, ".mp3") {
			return "", "", "", false
		}
		return "m4b", "Merge to M4B", "Reassemble chapter MP3s into a single M4B? The chapter files will be removed.", true
	}

	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".m4b":
		return "mp3", "Split to MP3", "Split this book into per-chapter MP3 files? The original M4B will be removed.", true
	case ".mp3":
		dir := filepath.Dir(filePath)
		if !hasFilesWithExt(dir, ".mp3") {
			return "", "", "", false
		}
		return "m4b", "Merge to M4B", "Reassemble chapter MP3s into a single M4B? The chapter files will be removed.", true
	default:
		return "", "", "", false
	}
}

func hasFilesWithExt(dirPath string, ext string) bool {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return false
	}
	ext = strings.ToLower(strings.TrimSpace(ext))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.EqualFold(filepath.Ext(e.Name()), ext) {
			return true
		}
	}
	return false
}

// handleBookDetail renders the detail page for a single book.
func (s *Server) handleBookDetail(c *gin.Context) {
	ctx := c.Request.Context()

	// Accept either a numeric book ID or an ASIN. Links from Diagnostics
	// (and other ASIN-keyed surfaces) pass the ASIN, which isn't numeric.
	param := strings.TrimSpace(c.Param("id"))
	var book *database.Book
	var err error
	if id, perr := strconv.ParseInt(param, 10, 64); perr == nil {
		book, err = s.db.GetBook(ctx, id)
	} else {
		book, err = s.db.GetBookByASIN(ctx, param)
	}
	if err != nil || book == nil {
		c.HTML(http.StatusNotFound, "dashboard.html", gin.H{"Error": "Book not found"})
		return
	}

	folderPath, files := buildBookFileDetails(book.FilePath)
	fileInfo := s.buildBookFileInfo(ctx, book)
	_, detailAccounts := s.libraryAccountData(ctx, []database.Book{*book})

	data := gin.H{
		"Book":                    book,
		"Page":                    "library",
		"BookFolderPath":          folderPath,
		"BookFiles":               files,
		"BookFileCount":           len(files),
		"BookFileInfo":            fileInfo,
		"BookAction":              buildLibraryBookActions([]database.Book{*book}, s.autoQueueMode(ctx) == library.AutoQueueMissing)[book.ID],
		"BookDestinationStatuses": s.bookDestinationStatuses(ctx, book.ID),
		"BookAccountNames":        detailAccounts[book.ID],
	}

	if c.Query("view") == "modal" || c.GetHeader("HX-Request") == "true" {
		c.HTML(http.StatusOK, "book_detail_panel.html", data)
		return
	}

	c.HTML(http.StatusOK, "book_detail.html", data)
}

type bookFileDetail struct {
	Name         string
	RelativePath string
	SizeBytes    int64
	SizeLabel    string
	ModifiedAt   string
	IsPrimary    bool
}

func buildBookFileDetails(storedPath string) (string, []bookFileDetail) {
	storedPath = strings.TrimSpace(storedPath)
	if storedPath == "" {
		return "", nil
	}

	cleanPath := filepath.Clean(storedPath)
	info, err := os.Stat(cleanPath)
	if err != nil {
		if filepath.Ext(cleanPath) != "" {
			return filepath.Dir(cleanPath), nil
		}
		return cleanPath, nil
	}

	folderPath := cleanPath
	primaryPath := ""
	if !info.IsDir() {
		folderPath = filepath.Dir(cleanPath)
		primaryPath = cleanPath
	}

	entries := make([]bookFileDetail, 0, 8)
	_ = filepath.WalkDir(folderPath, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}

		fi, err := d.Info()
		if err != nil {
			return nil
		}

		relPath := d.Name()
		if rel, err := filepath.Rel(folderPath, path); err == nil {
			relPath = rel
		}

		entries = append(entries, bookFileDetail{
			Name:         d.Name(),
			RelativePath: relPath,
			SizeBytes:    fi.Size(),
			SizeLabel:    humanFileSize(fi.Size()),
			ModifiedAt:   fi.ModTime().Format("2006-01-02 15:04"),
			IsPrimary:    path == primaryPath,
		})
		return nil
	})

	sort.Slice(entries, func(i, j int) bool {
		left := strings.ToLower(entries[i].RelativePath)
		right := strings.ToLower(entries[j].RelativePath)
		if left == right {
			return entries[i].RelativePath < entries[j].RelativePath
		}
		return left < right
	})

	for i := range entries {
		entries[i].IsPrimary = false
	}

	// For multi-file books, choose the first audio file in playback-order-ish
	// filename sorting instead of the persisted file path (which may be stale
	// or arbitrary for chapter sets).
	audioIndexes := make([]int, 0, len(entries))
	for i := range entries {
		if isAudioFile(entries[i].RelativePath) {
			audioIndexes = append(audioIndexes, i)
		}
	}

	if len(audioIndexes) > 1 {
		entries[audioIndexes[0]].IsPrimary = true
		return folderPath, entries
	}

	if primaryPath != "" {
		for i := range entries {
			fullPath := filepath.Join(folderPath, entries[i].RelativePath)
			if filepath.Clean(fullPath) == primaryPath {
				entries[i].IsPrimary = true
				return folderPath, entries
			}
		}
	}

	if len(audioIndexes) == 1 {
		entries[audioIndexes[0]].IsPrimary = true
	}

	return folderPath, entries
}

func buildDeleteMediaConfirm(title string, autoQueueNew bool) string {
	title = strings.TrimSpace(title)
	autoQueueNote := ""
	if autoQueueNew {
		autoQueueNote = " Auto-queue is enabled and redownload will start immediately."
	}
	if title == "" {
		return "Delete downloaded files and reset this book to New?" + autoQueueNote
	}
	return fmt.Sprintf("Delete downloaded files for '%s' and reset status to New?%s", title, autoQueueNote)
}

func isAudioFile(path string) bool {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	switch ext {
	case "mp3", "m4b", "m4a", "aac", "flac", "ogg", "opus", "wav":
		return true
	default:
		return false
	}
}

// bookFileInfoTag is one row of the raw-tag list on the File info
// block. Stays as a slice rather than a map so the template can render
// in a deterministic order — the ffprobe map iteration order is
// otherwise nondeterministic and shuffles between requests.
type bookFileInfoTag struct {
	Key   string
	Value string
}

// bookFileInfoView is the view-model for the "File info" block on
// Book Details. Every field is independently optional — the template
// uses zero values + an empty tag list to silently omit rows so a
// degraded probe (file moved, container quirks) still renders a
// useful partial card instead of a hard failure.
type bookFileInfoView struct {
	Path            string
	Extension       string
	SizeBytes       int64
	SizeLabel       string
	ModifiedAt      string
	Format          string
	Codec           string
	CodecLong       string
	BitRate         string
	SampleRate      string
	Channels        string
	ChapterCount    int
	HasArtwork      bool
	Duration        string
	ActivationBytes string
	Tags            []bookFileInfoTag
	ProbeError      string
}

// buildBookFileInfo populates the File info block for a book that is
// known to be on disk. Returns nil for books with no FilePath so the
// template can skip the whole section with a single nil check.
//
// The function tolerates partial failures: a missing file still
// surfaces what's in the DB; a probe that errors leaves Format/etc
// blank but keeps the size/modified-time rows. Activation bytes are
// fetched from the audible client when available (account-scoped),
// since they're what was used to decrypt this file — handy for
// re-decryption.
func (s *Server) buildBookFileInfo(ctx context.Context, book *database.Book) *bookFileInfoView {
	if book == nil || strings.TrimSpace(book.FilePath) == "" {
		return nil
	}

	v := &bookFileInfoView{
		Path:      book.FilePath,
		Extension: strings.TrimPrefix(strings.ToLower(filepath.Ext(book.FilePath)), "."),
	}

	if info, err := os.Stat(book.FilePath); err == nil && !info.IsDir() {
		v.SizeBytes = info.Size()
		v.SizeLabel = humanFileSize(info.Size())
		v.ModifiedAt = info.ModTime().Format("2006-01-02 15:04")
	}

	if s.ffmpeg != nil {
		probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		probe, err := s.ffmpeg.ProbeFile(probeCtx, book.FilePath)
		if err != nil {
			v.ProbeError = err.Error()
		} else if probe != nil {
			if probe.FormatLongName != "" {
				v.Format = probe.FormatLongName
			} else {
				v.Format = probe.FormatName
			}
			v.Codec = probe.AudioCodec
			v.CodecLong = probe.AudioCodecLong
			v.BitRate = formatProbeBitRate(probe.AudioBitRate, probe.BitRate)
			v.SampleRate = formatSampleRate(probe.SampleRate)
			v.Channels = formatChannels(probe.Channels, probe.ChannelLayout)
			v.ChapterCount = probe.ChapterCount
			v.HasArtwork = probe.HasArtwork
			if probe.DurationSec > 0 {
				v.Duration = formatDurationSeconds(probe.DurationSec)
			}
			// Size from ffprobe wins when stat failed (rare; usually
			// the same number).
			if v.SizeBytes == 0 && probe.Size > 0 {
				v.SizeBytes = probe.Size
				v.SizeLabel = humanFileSize(probe.Size)
			}
			v.Tags = sortedProbeTags(probe.Tags)
		}
	}

	// Activation bytes are per-account, not per-book — but the field
	// belongs on the file-info card because they're the secret that
	// decrypted this particular file. Skip silently when the audible
	// client isn't authenticated or the call errors.
	if s.audible != nil && s.audible.IsAuthenticated() {
		abCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if resp, err := s.audible.GetActivationBytes(abCtx); err == nil && resp != nil {
			v.ActivationBytes = resp.ActivationBytes
		}
	}

	return v
}

// formatProbeBitRate picks the most informative of two bit-rate
// candidates (audio stream first, container second) and converts
// bits/sec → "128 kb/s". ffprobe sometimes reports "0" or "" for
// the audio stream on lossy containers — fall back to the container.
func formatProbeBitRate(streamBPS, containerBPS string) string {
	pick := streamBPS
	if pick == "" || pick == "0" {
		pick = containerBPS
	}
	if pick == "" || pick == "0" {
		return ""
	}
	var bps int64
	if _, err := fmt.Sscanf(pick, "%d", &bps); err != nil || bps <= 0 {
		return ""
	}
	return fmt.Sprintf("%d kb/s", bps/1000)
}

func formatSampleRate(raw string) string {
	if raw == "" {
		return ""
	}
	var hz int64
	if _, err := fmt.Sscanf(raw, "%d", &hz); err != nil || hz <= 0 {
		return ""
	}
	if hz%1000 == 0 {
		return fmt.Sprintf("%d kHz", hz/1000)
	}
	return fmt.Sprintf("%.1f kHz", float64(hz)/1000.0)
}

func formatChannels(n int, layout string) string {
	if n <= 0 {
		return ""
	}
	if layout != "" {
		return fmt.Sprintf("%d (%s)", n, layout)
	}
	switch n {
	case 1:
		return "1 (mono)"
	case 2:
		return "2 (stereo)"
	}
	return fmt.Sprintf("%d", n)
}

func formatDurationSeconds(sec float64) string {
	total := int(sec)
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%dh %dm %ds", h, m, s)
	}
	if m > 0 {
		return fmt.Sprintf("%dm %ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

// sortedProbeTags returns the tag map as a slice. Container-level
// identity tags (encoder, major_brand, asin, series) bubble to the
// top so the most useful info renders first; the rest sort
// alphabetically. Empty values are dropped.
func sortedProbeTags(tags map[string]string) []bookFileInfoTag {
	if len(tags) == 0 {
		return nil
	}
	priority := map[string]int{
		"encoder":           1,
		"major_brand":       2,
		"minor_version":     3,
		"compatible_brands": 4,
		"asin":              5,
		"series":            6,
		"series-part":       7,
		"title":             8,
		"artist":            9,
		"album_artist":      10,
		"album":             11,
		"date":              12,
		"genre":             13,
		"language":          14,
		"media_type":        15,
	}
	out := make([]bookFileInfoTag, 0, len(tags))
	for k, val := range tags {
		if strings.TrimSpace(val) == "" {
			continue
		}
		out = append(out, bookFileInfoTag{Key: k, Value: val})
	}
	sort.Slice(out, func(i, j int) bool {
		pi, oki := priority[out[i].Key]
		pj, okj := priority[out[j].Key]
		switch {
		case oki && okj:
			return pi < pj
		case oki:
			return true
		case okj:
			return false
		default:
			return out[i].Key < out[j].Key
		}
	})
	return out
}

func humanFileSize(sizeBytes int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	size := float64(sizeBytes)
	unitIdx := 0
	for size >= 1024 && unitIdx < len(units)-1 {
		size /= 1024
		unitIdx++
	}
	if unitIdx == 0 {
		return fmt.Sprintf("%d %s", sizeBytes, units[unitIdx])
	}
	return fmt.Sprintf("%.1f %s", size, units[unitIdx])
}

// handleDownloads renders the pipeline page (Active / Waiting / Failed
// / Completed tabs over the worker-pool view).
//
// The Completed tab is windowed because completed history grows
// unbounded on a busy install — the UI is much more useful when scoped
// to "what just finished". Default window is 24h; supported values are
// 24h, 7d, 30d, all. Selected via ?completed_window=…
func (s *Server) handleDownloads(c *gin.Context) {
	ctx := c.Request.Context()
	_, _ = s.clearStaleFailedDownloads(ctx)

	activeStatus := database.DownloadStatusActive
	active, _ := s.db.ListDownloads(ctx, &activeStatus)
	pendingStatus := database.DownloadStatusPending
	pending, _ := s.db.ListDownloads(ctx, &pendingStatus)
	completeStatus := database.DownloadStatusComplete
	completeAll, _ := s.db.ListDownloads(ctx, &completeStatus)
	failedStatus := database.DownloadStatusFailed
	allFailed, _ := s.db.ListDownloads(ctx, &failedStatus)
	recentErrors := deduplicateFailedByASIN(allFailed)
	queueState := s.downloads.QueueState()

	window := parseCompletedWindow(c.Query("completed_window"))
	complete := filterCompletedByWindow(completeAll, window)

	rowsForTitles := make([]database.DownloadQueue, 0, len(active)+len(pending)+len(completeAll)+len(allFailed))
	rowsForTitles = append(rowsForTitles, active...)
	rowsForTitles = append(rowsForTitles, pending...)
	rowsForTitles = append(rowsForTitles, completeAll...)
	rowsForTitles = append(rowsForTitles, allFailed...)

	// Tab default is "active" — most common landing intent. Tab=completed
	// shows the windowed slice; the other tabs ignore the window param.
	tab := strings.ToLower(strings.TrimSpace(c.Query("tab")))
	switch tab {
	case "active", "waiting", "failed", "completed":
	default:
		tab = "active"
	}

	c.HTML(http.StatusOK, "downloads.html", s.withSidebar(c, gin.H{
		"Active":              active,
		"Pending":             pending,
		"Complete":            complete,
		"CompleteTotal":       len(completeAll),
		"RecentErrors":        recentErrors,
		"DownloadTitles":      s.getDownloadTitles(ctx, rowsForTitles),
		"QueuePaused":         queueState.Paused,
		"QueuePauseReason":    queueState.Reason,
		"QueuePausedAt":       queueState.PausedAt,
		"AccountCooldowns":    s.downloads.AccountCooldowns(),
		"Page":                "pipeline",
		"ActiveTab":           tab,
		"CompletedWindow":     window,
		"CompletedWindowOpts": completedWindowOptions(),
	}))
}

// completedWindowOption is a single option in the Completed tab's
// time-window selector.
type completedWindowOption struct {
	Value string
	Label string
}

func completedWindowOptions() []completedWindowOption {
	return []completedWindowOption{
		{Value: "24h", Label: "Last 24 hours"},
		{Value: "7d", Label: "Last 7 days"},
		{Value: "30d", Label: "Last 30 days"},
		{Value: "all", Label: "All time"},
	}
}

// parseCompletedWindow normalizes the ?completed_window= value. Anything
// unrecognized falls back to "24h" so the Completed tab never shows the
// firehose of all-time history on a casual click-through.
func parseCompletedWindow(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "7d":
		return "7d"
	case "30d":
		return "30d"
	case "all":
		return "all"
	default:
		return "24h"
	}
}

// filterCompletedByWindow returns the subset of completed download rows
// whose CompletedAt timestamp falls within the chosen window. "all"
// returns the input as-is. Rows with a nil CompletedAt fall back to
// UpdatedAt so legacy rows that never recorded a completion stamp still
// show up under wider windows.
func filterCompletedByWindow(rows []database.DownloadQueue, window string) []database.DownloadQueue {
	if window == "all" {
		return rows
	}
	var cutoff time.Duration
	switch window {
	case "7d":
		cutoff = 7 * 24 * time.Hour
	case "30d":
		cutoff = 30 * 24 * time.Hour
	default:
		cutoff = 24 * time.Hour
	}
	threshold := time.Now().Add(-cutoff)
	out := make([]database.DownloadQueue, 0, len(rows))
	for _, r := range rows {
		ts := r.UpdatedAt
		if r.CompletedAt != nil {
			ts = *r.CompletedAt
		}
		if ts.After(threshold) {
			out = append(out, r)
		}
	}
	return out
}

// deduplicateFailedByASIN returns at most one entry per ASIN from a slice of
// failed download queue rows, keeping the most recently updated entry.
func deduplicateFailedByASIN(rows []database.DownloadQueue) []database.DownloadQueue {
	seen := make(map[string]int, len(rows)) // asin → index in result
	result := make([]database.DownloadQueue, 0, len(rows))
	for _, r := range rows {
		if i, ok := seen[r.ASIN]; ok {
			if r.UpdatedAt.After(result[i].UpdatedAt) {
				result[i] = r
			}
		} else {
			seen[r.ASIN] = len(result)
			result = append(result, r)
		}
	}
	return result
}

// clearStaleFailedDownloads reconciles failed download rows for books that are already complete on disk.
func (s *Server) clearStaleFailedDownloads(ctx context.Context) (int, error) {
	failedStatus := database.DownloadStatusFailed
	failed, err := s.db.ListDownloads(ctx, &failedStatus)
	if err != nil {
		return 0, err
	}

	cleared := 0
	for _, row := range failed {
		book, err := s.db.GetBookByASIN(ctx, row.ASIN)
		if err != nil || book == nil {
			continue
		}
		if book.Status != database.BookStatusComplete || strings.TrimSpace(book.FilePath) == "" {
			continue
		}
		if _, err := os.Stat(book.FilePath); err != nil {
			continue
		}

		row.Status = database.DownloadStatusCancelled
		row.Error = ""
		row.Progress = 1
		now := time.Now()
		row.CompletedAt = &now

		if err := s.db.UpdateDownload(ctx, &row); err != nil {
			webLog.Warn().Err(err).Int64("download_id", row.ID).Str("asin", row.ASIN).Msg("failed to clear stale failed download")
			continue
		}
		cleared++
	}

	if cleared > 0 {
		webLog.Info().Int("count", cleared).Msg("cleared stale failed downloads")
	}

	return cleared, nil
}

// handleSettings renders the settings page.
func (s *Server) handleSettings(c *gin.Context) {
	ctx := c.Request.Context()
	data := s.settingsPageData(ctx)
	// Security lives as a section on this page, so pull in its fields too
	// (AuthMethod, AuthRequired, APIKey, Username, etc). Without this the
	// <select>s would render empty and default to the first <option>, and
	// the API key field would look blank even though it's seeded.
	for k, v := range s.securityPageData(ctx, c) {
		// Don't let Page="security" leak in from securityPageData — the
		// sidebar highlight needs to stay on Settings.
		if k == "Page" {
			continue
		}
		data[k] = v
	}
	c.HTML(http.StatusOK, "settings.html", s.withSidebar(c, data))
}

// handleTagProfileSelect persists the active tag profile. Strict validation
// at this boundary — the user picked something explicitly, so silent
// fallback to Basic on a typo would hide a real form bug or stale browser tab.
func (s *Server) handleTagProfileSelect(c *gin.Context) {
	parsed, ok := audio.ParseTagProfileStrict(c.PostForm("tag_profile"))
	if !ok {
		s.renderAuthPage(c, http.StatusBadRequest, gin.H{"Error": "Unknown tag profile."})
		return
	}
	if err := s.db.SetSetting(c.Request.Context(), audio.SettingKeyTagProfile, string(parsed)); err != nil {
		s.renderAuthPage(c, http.StatusInternalServerError, gin.H{"Error": "Failed to set tag profile: " + err.Error()})
		return
	}
	s.renderAuthPage(c, http.StatusOK, gin.H{
		"Success": "Tag profile set to \"" + parsed.Label() + "\". Applied to subsequent downloads — already-organized books are unchanged.",
	})
}

func (s *Server) settingsPageData(ctx context.Context) gin.H {
	authData := s.authBaseData(ctx)

	syncSchedule, _ := s.db.GetSetting(ctx, "sync_schedule")
	syncEnabled := s.settingBool(ctx, "sync_enabled", true)
	syncMode := s.settingString(ctx, "sync_mode", "full")
	syncAutoQueueMode := s.autoQueueMode(ctx)
	coverageBasis := s.coverageBasis(ctx)
	outputFormat, _ := s.db.GetSetting(ctx, "output_format")
	if outputFormat == "" {
		outputFormat = "m4b"
	}
	plexSectionPath, _ := s.db.GetSetting(ctx, "plex_section_path")

	// Auto-fetch from Plex API if we have a section ID but no saved path.
	if plexSectionPath == "" {
		if sectionID, _ := s.db.GetSetting(ctx, "plex_section_id"); sectionID != "" {
			plexURL, plexToken := s.getPlexSettings(ctx)
			if plexURL != "" && plexToken != "" {
				if fetched, err := s.plexSectionLocation(ctx, plexURL, plexToken, sectionID); err == nil && fetched != "" {
					plexSectionPath = fetched
					_ = s.db.SetSetting(ctx, "plex_section_path", fetched)
				} else if err != nil {
					webLog.Debug().Err(err).Str("section_id", sectionID).Msg("plex section path not available from API")
				}
			}
		}
	}

	embedCover := s.settingBool(ctx, "embed_cover", true)
	chapterFile := s.settingBool(ctx, "chapter_file", true)
	plexMatchFile := s.settingBool(ctx, "plexmatch_file", true)
	downloadConcurrency := s.settingInt(ctx, "download_concurrency", 0)
	decryptConcurrency := s.settingInt(ctx, "decrypt_concurrency", 0)
	processConcurrency := s.settingInt(ctx, "process_concurrency", 0)
	authorDirTemplate := s.settingString(ctx, organizer.SettingKeyAuthorDirTemplate, organizer.DefaultAuthorDirTemplate)
	bookDirTemplate := s.settingString(ctx, organizer.SettingKeyBookDirTemplate, organizer.DefaultBookDirTemplate)
	fileNameTemplate := s.settingString(ctx, organizer.SettingKeyFileNameTemplate, organizer.DefaultFileNameTemplate)

	logLevel := logging.GetLevel()
	logFileCfg := logging.GetFileConfig()
	logFileEnabled := s.settingBool(ctx, "log_file_enabled", logFileCfg.Enabled)
	logFilePath := s.settingString(ctx, "log_file_path", logFileCfg.Path)
	logFileMaxSizeMB := s.settingInt(ctx, "log_file_max_size_mb", logFileCfg.MaxSizeMB)
	logFileMaxBackups := s.settingInt(ctx, "log_file_max_backups", logFileCfg.MaxBackups)
	logFileMaxAgeDays := s.settingInt(ctx, "log_file_max_age_days", logFileCfg.MaxAgeDays)
	logFileCompress := s.settingBool(ctx, "log_file_compress", logFileCfg.Compress)

	hostPath := detectHostMountPath(s.audiobooksPath)

	devices, _ := s.db.ListDevices(ctx)

	// Tag profile selector (PR-A): which set of metadata atoms to embed.
	tagProfile := audio.ResolveTagProfile(ctx, s.db)
	tagProfiles := make([]gin.H, 0, len(audio.AllTagProfiles()))
	for _, p := range audio.AllTagProfiles() {
		tagProfiles = append(tagProfiles, gin.H{
			"Value":       string(p),
			"Label":       p.Label(),
			"Description": p.Description(),
		})
	}

	data := gin.H{
		"SyncSchedule":         syncSchedule,
		"SyncEnabled":          syncEnabled,
		"SyncMode":             syncMode,
		"SyncAutoQueueMode":    string(syncAutoQueueMode),
		"CoverageBasis":        coverageBasis,
		"OutputFormat":         outputFormat,
		"NativeAudiobooksPath": hostPath,
		"PlexSectionPath":      plexSectionPath,
		"EmbedCover":           embedCover,
		"ChapterFile":          chapterFile,
		"PlexMatchFile":        plexMatchFile,
		"DownloadConcurrency":  downloadConcurrency,
		"DecryptConcurrency":   decryptConcurrency,
		"ProcessConcurrency":   processConcurrency,
		"AuthorDirTemplate":    authorDirTemplate,
		"BookDirTemplate":      bookDirTemplate,
		"FileNameTemplate":     fileNameTemplate,
		"LogLevel":             logLevel,
		"LogFileEnabled":       logFileEnabled,
		"LogFilePath":          logFilePath,
		"LogFileMaxSizeMB":     logFileMaxSizeMB,
		"LogFileMaxBackups":    logFileMaxBackups,
		"LogFileMaxAgeDays":    logFileMaxAgeDays,
		"LogFileCompress":      logFileCompress,
		"Devices":              devices,
		"Page":                 "settings",
		"AudiobooksPath":       s.audiobooksPath,
		"DownloadsPath":        s.downloadsPath,
		"ConfigPath":           s.configPath,

		// Tag profile selector (PR-A)
		"TagProfile":  string(tagProfile),
		"TagProfiles": tagProfiles,

		// Library destinations (PR-C UI). Sensitive fields stripped.
		"Destinations": s.destinationsForView(ctx),
	}

	for k, v := range authData {
		data[k] = v
	}

	data["Page"] = "settings"
	return data
}

// bookDestinationStatusView is one row in the per-destination sync list
// rendered on the book detail modal. Sync state is mapped to a small
// vocabulary the template can render as a badge.
type bookDestinationStatusView struct {
	ID          string
	DisplayName string
	Type        string
	TypeLabel   string
	State       string // "synced" | "syncing" | "pending" | "failed" | "orphaned" | "removed" | "not_configured"
	Label       string // human label for the state badge
}

// bookDestinationStatuses joins enabled destinations with the per-book
// sync table. Destinations that haven't been touched for this book yet
// surface as "Pending" — gives the user a clear picture of where the
// book has and hasn't landed.
func (s *Server) bookDestinationStatuses(ctx context.Context, bookID int64) []bookDestinationStatusView {
	rows, err := s.db.ListLibraryDestinations(ctx)
	if err != nil || len(rows) == 0 {
		return nil
	}
	syncs, _ := s.db.GetBookDestinations(ctx, bookID)
	byDestID := make(map[string]database.BookDestination, len(syncs))
	for _, s := range syncs {
		byDestID[s.DestinationID] = s
	}

	out := make([]bookDestinationStatusView, 0, len(rows))
	for _, r := range rows {
		if !r.Enabled {
			continue
		}
		v := bookDestinationStatusView{
			ID:          r.ID,
			DisplayName: r.DisplayName,
			Type:        string(r.Type),
			TypeLabel:   destinationTypeLabel(r.Type),
		}
		if sync, ok := byDestID[r.ID]; ok {
			switch sync.SyncState {
			case database.BookDestSyncSynced:
				v.State, v.Label = "synced", "Synced"
			case database.BookDestSyncSyncing:
				v.State, v.Label = "syncing", "Syncing"
			case database.BookDestSyncFailed:
				v.State, v.Label = "failed", "Failed"
			case database.BookDestSyncOrphaned:
				v.State, v.Label = "orphaned", "Orphaned"
			case database.BookDestSyncRemovedFromDestination:
				v.State, v.Label = "removed", "Removed"
			default:
				v.State, v.Label = "pending", "Pending"
			}
		} else {
			v.State, v.Label = "pending", "Pending"
		}
		out = append(out, v)
	}
	return out
}

// bookPresenceChip is one cell in the Library page's Presence column.
// One chip per "place this book could live": local disk + each enabled
// destination. Lit chips indicate the book is present; dimmed chips
// indicate the book hasn't landed there yet. Failed sync gets a red
// halo, in-flight sync gets a cyan halo.
type bookPresenceChip struct {
	Kind        string // "disk" | "destination"
	Type        string // "plex" | "emby" | "jellyfin" | "abs" | "" for disk
	LogoURL     string // empty for disk (template renders an HDD svg)
	DisplayName string // tooltip
	State       string // "present" | "synced" | "pending" | "syncing" | "failed"
	Lit         bool
}

// computeBookPresence projects the per-book disk + destination state
// into a slice of chips ready for the template. Returns a map keyed by
// book ID. Issues one GetBookDestinations per book — fine at page sizes
// in the tens; if libraries get larger we can add a bulk DB call later.
func (s *Server) computeBookPresence(ctx context.Context, books []database.Book) map[int64][]bookPresenceChip {
	out := make(map[int64][]bookPresenceChip, len(books))
	if len(books) == 0 {
		return out
	}
	dests, err := s.db.ListLibraryDestinations(ctx)
	if err != nil {
		dests = nil
	}
	// Pre-filter to enabled destinations; build a stable ordering so the
	// chips don't shuffle between renders.
	enabled := make([]database.LibraryDestination, 0, len(dests))
	for _, d := range dests {
		if d.Enabled {
			enabled = append(enabled, d)
		}
	}

	for i := range books {
		b := &books[i]
		chips := make([]bookPresenceChip, 0, 1+len(enabled))
		hasDisk := strings.TrimSpace(b.FilePath) != ""
		diskState := "pending"
		if hasDisk {
			diskState = "present"
		}
		chips = append(chips, bookPresenceChip{
			Kind:        "disk",
			DisplayName: "Local audiobooks directory",
			State:       diskState,
			Lit:         hasDisk,
		})

		if len(enabled) > 0 {
			syncs, _ := s.db.GetBookDestinations(ctx, b.ID)
			byDestID := make(map[string]database.BookDestination, len(syncs))
			for _, ss := range syncs {
				byDestID[ss.DestinationID] = ss
			}
			managed := s.hearthShelfManaged(ctx)
			for _, d := range enabled {
				// A HearthShelf connection is an `abs` row; badge it as
				// HearthShelf so the chip matches what the user connected.
				kind := string(d.Type)
				if _, ok := managed[d.ID]; ok && d.Type == database.LibraryDestinationTypeABS {
					kind = "hearthshelf"
				}
				chip := bookPresenceChip{
					Kind:        "destination",
					Type:        kind,
					LogoURL:     destinationLogoPath(kind),
					DisplayName: d.DisplayName,
					State:       "pending",
				}
				if sync, ok := byDestID[d.ID]; ok {
					switch sync.SyncState {
					case database.BookDestSyncSynced:
						chip.State, chip.Lit = "synced", true
					case database.BookDestSyncSyncing:
						chip.State = "syncing"
					case database.BookDestSyncFailed:
						chip.State = "failed"
					case database.BookDestSyncOrphaned:
						chip.State = "orphaned"
					case database.BookDestSyncRemovedFromDestination:
						chip.State = "removed"
					}
				}
				chips = append(chips, chip)
			}
		}
		out[b.ID] = chips
	}
	return out
}

// hsManagedSnapshot is one cached read of the HearthShelf connection list.
//
// Both fields are written once, before the snapshot is published, and never
// touched again - that immutability is what makes it safe to hand the same map
// to concurrent readers.
type hsManagedSnapshot struct {
	byDestID map[string]hearthshelf.Connection
	at       time.Time
}

// hearthShelfManaged returns the destinations the HearthShelf connect flow
// created, cached for a short window.
//
// The cache exists because the destinations page builds a summary per row and
// each lookup otherwise decrypts the stored connections blob again. The window
// is deliberately tiny - this only drives a logo, so briefly stale is harmless,
// while a long TTL would leave a just-connected destination wearing the wrong
// icon until it expired.
//
// The returned map MUST NOT be mutated by callers: it is shared by every
// concurrent reader of the current snapshot. Refreshing builds a new map and
// swaps the pointer, so a reader holding the old one is unaffected.
//
// A racing refresh may run the lookup twice and one result is discarded. That
// is deliberate - this is a 2-second cosmetic cache, and a mutex here would
// serialize every destination card behind a DB read plus a decrypt.
func (s *Server) hearthShelfManaged(ctx context.Context) map[string]hearthshelf.Connection {
	if snap := s.hsManaged.Load(); snap != nil && time.Since(snap.at) < 2*time.Second {
		return snap.byDestID
	}
	fresh := &hsManagedSnapshot{
		byDestID: hearthshelf.ManagedDestinationIDs(ctx, s.db, s.credBox),
		at:       time.Now(),
	}
	s.hsManaged.Store(fresh)
	return fresh.byDestID
}

// destinationLogoPath mirrors the destLogo template func so the Go-side
// presence builder can reuse the same URL mapping without going through
// the template layer.
func destinationLogoPath(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "plex":
		return "/static/plex.png"
	case "emby":
		return "/static/emby.png"
	case "jellyfin":
		return "/static/jellyfin.png"
	case "abs", "audiobookshelf":
		return "/static/audiobookshelf.png"
	case "hearthshelf":
		return "/static/hearthshelf.png"
	}
	return ""
}

// sidebarData is the per-render snapshot used by the sidebar in base.html:
// the badge counts, version, and uptime string. Computed cheaply per full-
// page render (a handful of LIMIT 1 / len() queries) — for HTMX fragment
// responses the value is omitted since base.html isn't part of the swap.
type sidebarData struct {
	NewBooks        int
	ActiveDL        int
	FailedDestAlert int
	Version         string
	Uptime          string
	Healthy         bool // true when no failed destinations and Audible auth is good
}

// computeSidebar gathers the fields the sidebar template renders. Cheap
// enough to call per full-page request (a few LIMIT-1 counts), but the
// numbers are stale across the lifetime of the page; the dashboard and
// pipeline pages refresh them on their HTMX polls anyway.
func (s *Server) computeSidebar(ctx context.Context) sidebarData {
	out := sidebarData{
		Version: serverVersion(),
		Uptime:  formatUptime(time.Since(s.startedAt)),
	}

	newStatus := database.BookStatusNew
	_, newCount, _ := s.db.ListBooks(ctx, database.BookFilter{Status: &newStatus, Limit: 1})
	out.NewBooks = newCount

	activeStatus := database.DownloadStatusActive
	activeDL, _ := s.db.ListDownloads(ctx, &activeStatus)
	out.ActiveDL = len(activeDL)

	// Failed-destination alert count drives the danger-styled badge on the
	// Destinations nav link. We look at the saved health column rather
	// than re-probing remotes — the dashboard's destination summaries do
	// the live probing on their own poll.
	if rows, err := s.db.ListLibraryDestinations(ctx); err == nil {
		for _, r := range rows {
			if !r.Enabled {
				continue
			}
			if r.LastHealthCheckOK != nil && !*r.LastHealthCheckOK {
				out.FailedDestAlert++
			}
		}
	}

	out.Healthy = out.FailedDestAlert == 0 && s.audibleAuthenticated()
	return out
}

// serverVersion returns a deterministic runtime version string:
// release builds: "<release>" (example: 0.6.1)
// dev builds: "<release>.<commit>-dev" or "<release>.<timestamp>-dev"
// If build metadata is missing, release falls back to 0.0.0.
func serverVersion() string {
	base := normalizeReleaseVersion(buildReleaseVersion)
	if base == "" {
		if info, ok := debug.ReadBuildInfo(); ok {
			base = normalizeReleaseVersion(info.Main.Version)
		}
	}
	if base == "" {
		base = "0.0.0"
	}

	channel := strings.ToLower(strings.TrimSpace(buildChannel))
	if channel == "release" {
		return base
	}

	ref := normalizeCommitRef(buildCommitRef)
	if ref == "" {
		if info, ok := debug.ReadBuildInfo(); ok {
			ref = normalizeCommitRef(buildInfoSetting(info, "vcs.revision"))
		}
	}
	if ref == "" {
		ref = normalizeBuildStamp(buildTimestamp)
	}
	if ref == "" {
		ref = runtimeVersionStamp
	}

	return fmt.Sprintf("%s.%s-dev", base, ref)
}

func normalizeReleaseVersion(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	if v == "" || strings.EqualFold(v, "dev") || strings.EqualFold(v, "(devel)") {
		return ""
	}
	return v
}

func normalizeCommitRef(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return ""
	}
	b := make([]rune, 0, len(v))
	for _, r := range v {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			b = append(b, r)
		}
	}
	if len(b) == 0 {
		return ""
	}
	if len(b) > 12 {
		b = b[:12]
	}
	return string(b)
}

func normalizeBuildStamp(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	b := make([]rune, 0, len(v))
	for _, r := range v {
		if r >= '0' && r <= '9' {
			b = append(b, r)
		}
	}
	if len(b) < 8 {
		return ""
	}
	if len(b) > 14 {
		b = b[:14]
	}
	return string(b)
}

func buildInfoSetting(info *debug.BuildInfo, key string) string {
	if info == nil {
		return ""
	}
	for _, s := range info.Settings {
		if s.Key == key {
			return s.Value
		}
	}
	return ""
}

// formatUptime returns a compact "6d 14h" / "3h 12m" / "47s" string.
func formatUptime(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		h := int(d / time.Hour)
		m := int(d/time.Minute) - h*60
		return fmt.Sprintf("%dh %dm", h, m)
	}
	days := int(d / (24 * time.Hour))
	h := int(d/time.Hour) - days*24
	return fmt.Sprintf("%dd %dh", days, h)
}

// withSidebar merges the sidebar snapshot into the page data map. Use on
// every full-page render so base.html can render the nav badges + footer.
// Plumbs the per-request CSRF token and current user from the gin context.
// Safe to call with a nil/empty data map.
func (s *Server) withSidebar(c *gin.Context, data gin.H) gin.H {
	if data == nil {
		data = gin.H{}
	}
	ctx := c.Request.Context()
	data["CSRFToken"] = auth.CSRFToken(c)
	if u := auth.CurrentUser(c); u != nil {
		data["CurrentUser"] = u
	}
	data["Sidebar"] = s.computeSidebar(ctx)
	if s.authMgr != nil && s.authMgr.CurrentMethod(ctx) == auth.AuthMethodNone {
		data["AuthNagShow"] = true
	}
	return data
}

// settingBool reads a boolean setting from DB, returning the given default
// when the key is absent (empty string).
func (s *Server) settingBool(ctx context.Context, key string, defaultVal bool) bool {
	v, _ := s.db.GetSetting(ctx, key)
	if v == "" {
		return defaultVal
	}
	return v == "true" || v == "1"
}

func (s *Server) resolveAutoQueueMode(ctx context.Context) (library.AutoQueueMode, error) {
	fallback := library.AutoQueueOff
	if s.sched != nil {
		fallback = s.sched.AutoQueueMode()
	}
	return library.ResolveAutoQueueMode(ctx, s.db, fallback)
}

func (s *Server) autoQueueMode(ctx context.Context) library.AutoQueueMode {
	mode, err := s.resolveAutoQueueMode(ctx)
	if err != nil {
		webLog.Error().Err(err).Msg("failed to resolve auto-queue mode")
		return library.AutoQueueOff
	}
	return mode
}

func (s *Server) settingString(ctx context.Context, key, defaultVal string) string {
	v, _ := s.db.GetSetting(ctx, key)
	v = strings.TrimSpace(v)
	if v == "" {
		return defaultVal
	}
	return v
}

func (s *Server) settingInt(ctx context.Context, key string, defaultVal int) int {
	v, _ := s.db.GetSetting(ctx, key)
	v = strings.TrimSpace(v)
	if v == "" {
		return defaultVal
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return defaultVal
	}
	return n
}

// detectHostMountPath tries to determine the host-side bind mount source for
// a container path by parsing /proc/self/mountinfo. Returns "" when the host
// path cannot be determined (e.g. running natively outside Docker).
func detectHostMountPath(containerPath string) string {
	// If not running in a container, there is no host vs container distinction.
	if _, err := os.Stat("/.dockerenv"); os.IsNotExist(err) {
		return ""
	}

	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	defer f.Close()

	// mountinfo format:  mount_id parent_id major:minor root mount_point ...
	// For bind mounts, "root" (field 3, 0-indexed) is the host path on the
	// underlying filesystem, and "mount_point" (field 4) is the container path.
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mountPoint := fields[4]
		if mountPoint != containerPath {
			continue
		}
		root := fields[3]
		// root="/" is common with ZFS datasets, BTRFS subvolumes, and
		// named Docker volumes where the filesystem root IS the mount.
		// In that case, look for a subvol= option or the mount source
		// after the "-" separator.
		if root != "/" {
			return root
		}

		// Find the "-" separator to reach fs_type and source.
		dashIdx := -1
		for i, f := range fields {
			if f == "-" {
				dashIdx = i
				break
			}
		}
		if dashIdx >= 0 && len(fields) > dashIdx+3 {
			superOpts := fields[dashIdx+3]
			// BTRFS: look for subvol= in super options.
			for _, opt := range strings.Split(superOpts, ",") {
				if strings.HasPrefix(opt, "subvol=") {
					return strings.TrimPrefix(opt, "subvol=")
				}
			}
		}

		// Cannot determine a meaningful host path.
		return ""
	}
	return ""
}

// handleSyncTrigger triggers a full sync (legacy endpoint, backward compatible).
func (s *Server) handleSyncTrigger(c *gin.Context) {
	s.triggerSync(c, library.SyncModeFull)
}

// handleQuickSyncTrigger triggers a quick sync (Audible library update only).
func (s *Server) handleQuickSyncTrigger(c *gin.Context) {
	s.triggerSync(c, library.SyncModeQuick)
}

// handleFullSyncTrigger triggers a full sync (Audible + filesystem + Plex).
func (s *Server) handleFullSyncTrigger(c *gin.Context) {
	s.triggerSync(c, library.SyncModeFull)
}

// handleSyncRetry re-runs the last sync with the same mode.
func (s *Server) handleSyncRetry(c *gin.Context) {
	mode := s.sync.LastMode()
	if mode == "" {
		mode = library.SyncModeFull
	}
	s.triggerSync(c, mode)
}

func (s *Server) triggerSync(c *gin.Context, mode library.SyncMode) {
	if !s.audibleAuthenticated() {
		msg := "Not authenticated — please sign in on the Settings page first."
		if c.GetHeader("HX-Request") == "true" {
			c.HTML(http.StatusOK, "sync_status.html", s.syncStatusData(library.SyncProgress{
				Status:  "failed",
				Message: msg,
				Error:   msg,
			}))
			return
		}
		c.JSON(http.StatusUnauthorized, gin.H{"error": msg})
		return
	}

	progress := s.sync.GetProgress()
	if progress.Running {
		if c.GetHeader("HX-Request") == "true" {
			c.HTML(http.StatusOK, "sync_status.html", s.syncStatusData(progress))
			return
		}
		c.JSON(http.StatusConflict, gin.H{"error": "sync already running"})
		return
	}

	autoQueueMode, err := s.resolveAutoQueueMode(c.Request.Context())
	if err != nil {
		webLog.Error().Err(err).Msg("failed to resolve auto-queue mode before sync")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not check auto-queue settings"})
		return
	}
	choice := c.PostForm("empty_library_auto_queue_choice")
	interactive := c.GetHeader("HX-Request") == "true"
	emptyLibrary := false
	if autoQueueMode != library.AutoQueueOff {
		emptyLibrary, err = s.downloads.LibraryIsEmpty(c.Request.Context())
		if err != nil {
			webLog.Error().Err(err).Msg("failed to check library before sync")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not check whether the library is empty"})
			return
		}
	}
	showWarning, skipAutoQueue, decisionErr := emptyLibraryQueueDecision(autoQueueMode, emptyLibrary, interactive, choice)
	if decisionErr != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid empty-library auto-queue choice"})
		return
	}
	if showWarning {
		c.HTML(http.StatusOK, "sync_empty_library_warning.html", gin.H{"SyncURL": syncTriggerURL(mode), "Mode": string(autoQueueMode)})
		return
	}
	if emptyLibrary && skipAutoQueue {
		webLog.Warn().Str("mode", string(mode)).Str("auto_queue_mode", string(autoQueueMode)).
			Msg("empty-library sync will run without auto-queueing")
	}
	s.runManualSync(mode, autoQueueMode, skipAutoQueue)
	if c.GetHeader("HX-Request") == "true" {
		started := s.sync.GetProgress()
		c.HTML(http.StatusOK, "sync_status.html", s.syncStatusData(started))
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"status": "started", "mode": string(mode)})
}

func syncTriggerURL(mode library.SyncMode) string {
	if mode == library.SyncModeQuick {
		return "/api/sync/quick"
	}
	return "/api/sync/full"
}

func emptyLibraryQueueDecision(mode library.AutoQueueMode, emptyLibrary, interactive bool, choice string) (bool, bool, error) {
	if choice != "" && choice != "skip" && choice != "continue" {
		return false, false, fmt.Errorf("invalid empty-library auto-queue choice")
	}
	if mode == library.AutoQueueOff {
		return false, false, nil
	}
	if emptyLibrary && interactive && choice == "" {
		return true, false, nil
	}
	skip := emptyLibrary && !interactive
	if choice == "skip" {
		skip = true
	}
	return false, skip, nil
}

func (s *Server) runManualSync(mode library.SyncMode, autoQueueMode library.AutoQueueMode, skipAutoQueue bool) {
	go func() {
		var added int
		var err error
		switch mode {
		case library.SyncModeQuick:
			added, err = s.sync.QuickSync(context.Background())
		default:
			added, err = s.sync.FullSync(context.Background())
		}
		if err != nil {
			if errors.Is(err, library.ErrSyncInProgress) {
				return
			}
			webLog.Error().Err(err).Str("mode", string(mode)).Msg("manual sync failed")
			return
		}
		webLog.Info().Int("added", added).Str("mode", string(mode)).Msg("manual sync complete")

		if skipAutoQueue {
			webLog.Info().Str("auto_queue_mode", string(autoQueueMode)).Msg("skipped auto-queue for this empty-library sync")
			return
		}
		queued, qErr := s.downloads.QueueAfterSync(context.Background(), autoQueueMode, added)
		if qErr != nil {
			webLog.Error().Err(qErr).Int("added", added).Int("queued", queued).Str("auto_queue_mode", string(autoQueueMode)).
				Msg("failed to auto-queue books after manual sync")
			return
		}
		if queued > 0 {
			webLog.Info().Int("added", added).Int("queued", queued).Str("auto_queue_mode", string(autoQueueMode)).
				Msg("auto-queued books after manual sync")
		}
	}()
}

// syncStatusData converts a SyncProgress into template data.
//
// When no sync is running, we also surface the last completed sync's
// summary (when it ran, how many books were found / added, status,
// error) so the panel doesn't look empty between runs. The data
// source has two layers:
//   - in-memory: SyncService keeps the last completed progress in
//     s.progress between runs, so as long as the process hasn't
//     restarted we can read it for free.
//   - DB fallback: on cold start the in-memory progress is zero-valued,
//     so we hit sync_history.GetLastSync to recover the most recent
//     row. Cheap (single indexed lookup) and only runs when needed.
func (s *Server) syncStatusData(progress library.SyncProgress) gin.H {
	phases := progress.Phases
	if len(phases) == 0 {
		phases = library.DefaultFullPhases()
	}
	data := gin.H{
		"Running":      progress.Running,
		"Mode":         string(progress.Mode),
		"Status":       progress.Status,
		"Message":      progress.Message,
		"Error":        progress.Error,
		"BooksFound":   progress.BooksFound,
		"BooksScanned": progress.BooksScanned,
		"BooksAdded":   progress.BooksAdded,
		"FilesFound":   progress.FilesFound,
		"PlexItems":    progress.PlexItems,
		"PlexScanned":  progress.PlexScanned,
		"Percent":      progress.Percent(),
		"Phases":       phases,
		"CurrentPhase": string(progress.CurrentPhase),
	}

	// "Idle" panel: surface last-run summary so the user sees what
	// happened on the previous sync. We treat the panel as idle when
	// the service isn't currently running.
	if !progress.Running {
		var (
			lastCompletedAt time.Time
			lastBooksFound  int
			lastBooksAdded  int
			lastStatus      string
			lastError       string
		)

		if !progress.CompletedAt.IsZero() {
			// In-memory state from the most recent run in this process.
			lastCompletedAt = progress.CompletedAt
			lastBooksFound = progress.BooksFound
			lastBooksAdded = progress.BooksAdded
			lastStatus = progress.Status
			lastError = progress.Error
		} else if row, err := s.db.GetLastSync(context.Background()); err == nil && row != nil {
			// Cold-start fallback — read the most recent sync_history row.
			if row.CompletedAt != nil {
				lastCompletedAt = *row.CompletedAt
			} else {
				lastCompletedAt = row.StartedAt
			}
			lastBooksFound = row.BooksFound
			lastBooksAdded = row.BooksAdded
			lastStatus = row.Status
			lastError = row.Error
		}

		data["LastCompletedAt"] = lastCompletedAt
		data["LastBooksFound"] = lastBooksFound
		data["LastBooksAdded"] = lastBooksAdded
		data["LastStatus"] = lastStatus
		data["LastError"] = lastError
		data["HasLastSync"] = !lastCompletedAt.IsZero()

		// Next auto-run: read the same cron string + enabled flag the
		// scheduler is configured from, parse it here, and project the
		// next fire time. Done in the web layer (rather than asking the
		// scheduler) so the panel reflects the persisted intent rather
		// than the in-process state — if the scheduler crashed and the
		// app is showing the panel, we still tell the user when their
		// library *should* refresh.
		dbCtx := context.Background()
		schedule, _ := s.db.GetSetting(dbCtx, "sync_schedule")
		schedule = strings.TrimSpace(schedule)
		enabledRaw, _ := s.db.GetSetting(dbCtx, "sync_enabled")
		// sync_enabled defaults to true when unset, matching the rest
		// of the app (s.settingBool's default is true at the readers).
		enabled := true
		if enabledRaw != "" {
			enabled = enabledRaw == "true"
		}

		data["SyncEnabled"] = enabled
		data["SyncSchedule"] = schedule

		if enabled && schedule != "" {
			if parsed, err := cron.ParseStandard(schedule); err == nil {
				next := parsed.Next(time.Now())
				if !next.IsZero() {
					data["NextSyncAt"] = next
					data["HasNextSync"] = true
				}
			} else {
				data["ScheduleInvalid"] = true
			}
		}
	}

	return data
}

// handleRunPhase triggers a single sync phase.
func (s *Server) handleRunPhase(c *gin.Context) {
	phaseName := c.Param("phase")
	phase := library.SyncPhase(phaseName)

	// Validate phase name
	valid := false
	for _, p := range library.DefaultFullPhases() {
		if p.Name == phase {
			valid = true
			break
		}
	}
	if !valid {
		if c.GetHeader("HX-Request") == "true" {
			c.HTML(http.StatusOK, "sync_status.html", s.syncStatusData(library.SyncProgress{
				Status: "failed", Message: "Unknown phase", Error: "Unknown phase: " + phaseName,
			}))
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid phase"})
		return
	}

	// Audible sync requires authentication
	if phase == library.PhaseAudibleSync && !s.audibleAuthenticated() {
		msg := "Not authenticated \u2014 please sign in on the Settings page first."
		if c.GetHeader("HX-Request") == "true" {
			c.HTML(http.StatusOK, "sync_status.html", s.syncStatusData(library.SyncProgress{
				Status: "failed", Message: msg, Error: msg,
			}))
			return
		}
		c.JSON(http.StatusUnauthorized, gin.H{"error": msg})
		return
	}

	progress := s.sync.GetProgress()
	if progress.Running {
		if c.GetHeader("HX-Request") == "true" {
			c.HTML(http.StatusOK, "sync_status.html", s.syncStatusData(progress))
			return
		}
		c.JSON(http.StatusConflict, gin.H{"error": "sync already running"})
		return
	}

	go func() {
		err := s.sync.RunPhase(context.Background(), phase)
		if err != nil {
			if errors.Is(err, library.ErrSyncInProgress) {
				return
			}
			webLog.Error().Err(err).Str("phase", phaseName).Msg("single phase run failed")
			return
		}
		webLog.Info().Str("phase", phaseName).Msg("single phase run complete")
	}()

	if c.GetHeader("HX-Request") == "true" {
		started := s.sync.GetProgress()
		c.HTML(http.StatusOK, "sync_status.html", s.syncStatusData(started))
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"status": "started", "phase": phaseName})
}

// handleSyncStatus renders sync progress for HTMX polling.
func (s *Server) handleSyncStatus(c *gin.Context) {
	progress := s.sync.GetProgress()
	c.HTML(http.StatusOK, "sync_status.html", s.syncStatusData(progress))
}

// handleSyncStatusJSON returns a machine-readable sync-status + library-health
// summary for external consumers (e.g. HearthShelf's admin integration card).
// Unlike handleSyncStatus this emits JSON, not an HTMX fragment, and unlike the
// full diagnostics compare it stays cheap: sync progress is in-memory and the
// status counts are a single grouped DB query (no remote inventory fetches).
func (s *Server) handleSyncStatusJSON(c *gin.Context) {
	progress := s.sync.GetProgress()

	counts, err := s.db.CountBooksByStatus(c.Request.Context())
	if err != nil {
		webLog.Warn().Err(err).Msg("sync status json: failed to count books by status")
		counts = map[database.BookStatus]int{}
	}

	statusCounts := make(map[string]int, len(counts))
	total := 0
	for status, n := range counts {
		statusCounts[string(status)] = n
		total += n
	}
	// "Failed" books are the actionable health signal an admin should be alerted
	// to; the full per-destination drift list remains behind /api/diagnostics/compare.
	failed := counts[database.BookStatusFailed]

	resp := gin.H{
		"running":       progress.Running,
		"status":        progress.Status,
		"message":       progress.Message,
		"error":         progress.Error,
		"started_at":    progress.StartedAt,
		"completed_at":  progress.CompletedAt,
		"books_total":   total,
		"books_failed":  failed,
		"status_counts": statusCounts,
		"has_issues":    failed > 0 || progress.Error != "",
	}
	c.JSON(http.StatusOK, resp)
}

// plexSyncForSync is the callback used by SyncService to perform a full Plex scan and then query the library.
func (s *Server) plexSyncForSync(ctx context.Context) (int, error) {
	plexURL, plexToken := s.getPlexSettings(ctx)
	if plexURL == "" || plexToken == "" {
		return 0, fmt.Errorf("Plex not configured")
	}
	sectionID, _ := s.db.GetSetting(ctx, "plex_section_id")
	sectionID = strings.TrimSpace(sectionID)
	if sectionID == "" {
		return 0, fmt.Errorf("Plex library section not configured")
	}

	// Trigger scan (full section scan)
	webLog.Debug().Str("section_id", sectionID).Msg("triggering Plex library scan")
	if err := s.plexTriggerSectionScan(ctx, plexURL, plexToken, sectionID, "", false); err != nil {
		return 0, fmt.Errorf("failed to trigger Plex scan: %w", err)
	}

	// Wait for scan to complete (or timeout) before querying library.
	webLog.Debug().Str("section_id", sectionID).Msg("waiting for Plex scan to complete")
	if err := s.waitForPlexScanCompletion(ctx, plexURL, plexToken, sectionID, 10*time.Minute); err != nil {
		return 0, fmt.Errorf("failed waiting for Plex scan to complete: %w", err)
	}

	webLog.Debug().Str("section_id", sectionID).Msg("Plex scan complete; querying library")
	return s.plexSectionItemCount(ctx, plexURL, plexToken, sectionID)
}

func (s *Server) waitForPlexScanCompletion(ctx context.Context, plexURL, token, sectionID string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Try to find additional identifiers (title/location) for the section.
	identifiers := []string{strings.TrimSpace(sectionID)}
	if secTitle, secLoc, err := s.plexSectionIdentifiers(ctx, plexURL, token, sectionID); err == nil {
		if secTitle != "" {
			identifiers = append(identifiers, strings.ToLower(secTitle))
		}
		if secLoc != "" {
			identifiers = append(identifiers, strings.ToLower(secLoc))
		}
	} else {
		webLog.Debug().Err(err).Str("section_id", sectionID).Msg("failed to resolve Plex section identifiers")
	}

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		// Use latest activity list to determine if a scan is in progress.
		activities, err := s.plexGetActivities(ctx, plexURL, token)
		if err != nil {
			return err
		}
		if !isPlexScanActive(activities, identifiers) {
			return nil
		}

		webLog.Debug().Str("section_id", sectionID).Msg("Plex scan still in progress")

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			continue
		}
	}
}

func (s *Server) plexSectionIdentifiers(ctx context.Context, plexURL, token, sectionID string) (title string, location string, err error) {
	sections, err := s.plexListSections(ctx, plexURL, token)
	if err != nil {
		return "", "", err
	}
	for _, sec := range sections {
		if strings.TrimSpace(sec.ID) != strings.TrimSpace(sectionID) {
			continue
		}
		if sec.Title != "" {
			title = sec.Title
		}
		if len(sec.Locations) > 0 {
			location = sec.Locations[0].Path
		}
		break
	}
	return title, location, nil
}

func isPlexScanActive(activities []plexActivity, identifiers []string) bool {
	// Normalize identifiers for searching
	norm := make([]string, 0, len(identifiers))
	for _, id := range identifiers {
		id = strings.TrimSpace(strings.ToLower(id))
		if id != "" {
			norm = append(norm, id)
		}
	}

	for _, act := range activities {
		ltype := strings.ToLower(act.Type)
		title := strings.ToLower(act.Title)
		sub := strings.ToLower(act.Subtitle)

		if strings.Contains(ltype, "scan") || strings.Contains(ltype, "refresh") || strings.Contains(title, "scan") || strings.Contains(title, "refresh") || strings.Contains(sub, "scan") || strings.Contains(sub, "refresh") {
			if len(norm) == 0 {
				return true
			}
			for _, id := range norm {
				if strings.Contains(title, id) || strings.Contains(sub, id) {
					return true
				}
			}
		}
	}
	return false
}

// handleQueueAll queues all eligible missing books for download.
func (s *Server) handleQueueAll(c *gin.Context) {
	ctx := c.Request.Context()

	count, err := s.downloads.QueueNewBooks(ctx)
	if err != nil {
		webLog.Error().Err(err).Msg("failed to queue new books")
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error(), "queued": count})
		return
	}

	c.JSON(http.StatusOK, gin.H{"queued": count})
}

// handleQueueBook queues a single book for download by ASIN.
func (s *Server) handleQueueBook(c *gin.Context) {
	ctx := c.Request.Context()
	asin := c.Param("asin")

	book, err := s.db.GetBookByASIN(ctx, asin)
	if err != nil || book == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "book not found"})
		return
	}

	didQueue, err := s.downloads.QueueBook(ctx, book.ID, book.ASIN, 0)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !didQueue {
		c.JSON(http.StatusOK, gin.H{"status": "skipped", "asin": asin, "reason": "already_exists_or_queued"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "queued", "asin": asin})
}

// handleCancelDownload cancels a queued download.
func (s *Server) handleCancelDownload(c *gin.Context) {
	ctx := c.Request.Context()

	var id int64
	if _, err := fmt.Sscanf(c.Param("id"), "%d", &id); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	if err := s.db.CancelDownload(ctx, id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "cancelled"})
}

// handleCancelActiveDownload aborts the in-flight pipeline stage for the
// given ASIN (download/decrypt/process/convert). Use this when a normal
// queue cancel can't help because the work is already running and possibly
// stuck on a stalled network read.
func (s *Server) handleCancelActiveDownload(c *gin.Context) {
	asin := strings.TrimSpace(c.Param("asin"))
	if asin == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing asin"})
		return
	}
	if !s.downloads.CancelActiveDownload(asin) {
		c.JSON(http.StatusNotFound, gin.H{"error": "no active pipeline item for that asin"})
		return
	}
	webLog.Info().Str("asin", asin).Msg("cancelled active pipeline item via UI")
	c.JSON(http.StatusOK, gin.H{"status": "cancelling"})
}

// handleCancelByASIN cancels pending queue rows and active processing for a book.
// Used by the Library table so users can stop work without navigating to Pipeline.
func (s *Server) handleCancelByASIN(c *gin.Context) {
	ctx := c.Request.Context()
	asin := strings.TrimSpace(c.Param("asin"))
	if asin == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing asin"})
		return
	}

	cancelledRows := 0

	// Wait for any rate-limit requeue transition before looking for pending rows.
	activeCancelled := s.downloads.CancelActiveDownload(asin)

	pendingStatus := database.DownloadStatusPending
	pendingRows, err := s.db.ListDownloads(ctx, &pendingStatus)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	for _, row := range pendingRows {
		if strings.TrimSpace(row.ASIN) != asin {
			continue
		}
		if err := s.db.CancelDownload(ctx, row.ID); err == nil {
			cancelledRows++
		}
	}

	activeStatus := database.DownloadStatusActive
	activeRows, err := s.db.ListDownloads(ctx, &activeStatus)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	for _, row := range activeRows {
		if strings.TrimSpace(row.ASIN) != asin {
			continue
		}
		if err := s.db.CancelDownload(ctx, row.ID); err == nil {
			cancelledRows++
		}
	}

	if cancelledRows == 0 && !activeCancelled {
		c.JSON(http.StatusNotFound, gin.H{"error": "no active or queued work for that asin"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":           "cancelling",
		"asin":             asin,
		"cancelled_rows":   cancelledRows,
		"active_cancelled": activeCancelled,
	})
}

// handleRetryDownload resets a failed download back to pending.
func (s *Server) handleRetryDownload(c *gin.Context) {
	ctx := c.Request.Context()

	var id int64
	if _, err := fmt.Sscanf(c.Param("id"), "%d", &id); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	if err := s.db.RetryDownload(ctx, id); err != nil {
		if errors.Is(err, database.ErrDownloadAlreadyQueued) {
			c.JSON(http.StatusOK, gin.H{"status": "already_queued"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "retrying"})
}

// handleRetryAllDownloads resets all failed downloads back to pending.
func (s *Server) handleRetryAllDownloads(c *gin.Context) {
	ctx := c.Request.Context()

	count, err := s.db.RetryAllDownloads(ctx)
	if err != nil {
		webLog.Error().Err(err).Msg("failed to retry all downloads")
		if c.GetHeader("HX-Request") == "true" {
			c.HTML(http.StatusOK, "sync_status.html", gin.H{"Message": "Retry failed: " + err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	msg := fmt.Sprintf("%d failed downloads re-queued.", count)
	if c.GetHeader("HX-Request") == "true" {
		c.HTML(http.StatusOK, "sync_status.html", gin.H{"Message": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{"retried": count})
}

// handlePauseDownloads pauses queue workers from claiming new jobs.
func (s *Server) handlePauseDownloads(c *gin.Context) {
	changed := s.downloads.Pause("paused manually from web UI")
	c.JSON(http.StatusOK, gin.H{"paused": true, "changed": changed})
}

// handleResumeDownloads resumes queue workers.
func (s *Server) handleResumeDownloads(c *gin.Context) {
	changed := s.downloads.Resume()
	c.JSON(http.StatusOK, gin.H{"paused": false, "changed": changed})
}

// handleDownloadsState returns queue pause/resume state for polling or UI actions.
func (s *Server) handleDownloadsState(c *gin.Context) {
	state := s.downloads.QueueState()
	c.JSON(http.StatusOK, state)
}

// handlePipelineState returns the current worker-pool and waiting-item snapshot.
func (s *Server) handlePipelineState(c *gin.Context) {
	c.JSON(http.StatusOK, s.downloads.PipelineSnapshot(c.Request.Context()))
}

// handleSSE streams pipeline and sync events via Server-Sent Events.
func (s *Server) handleSSE(c *gin.Context) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")

	dlID, dlEvents := s.downloads.Subscribe()
	defer s.downloads.Unsubscribe(dlID)

	syncID, syncEvents := s.sync.Subscribe()
	defer s.sync.Unsubscribe(syncID)

	ctx := c.Request.Context()
	poolTicker := time.NewTicker(3 * time.Second)
	defer poolTicker.Stop()

	// Prime the client with a full state snapshot on connect/reconnect.
	c.SSEvent("pipeline", s.downloads.PipelineSnapshot(ctx))

	c.Stream(func(w io.Writer) bool {
		select {
		case <-ctx.Done():
			return false
		case <-poolTicker.C:
			c.SSEvent("pipeline", s.downloads.PipelineSnapshot(ctx))
			return true
		case evt, ok := <-dlEvents:
			if !ok {
				return false
			}
			c.SSEvent("pipeline", evt)
			return true
		case evt, ok := <-syncEvents:
			if !ok {
				return false
			}
			c.SSEvent("sync", evt)
			return true
		}
	})
}

// handleSaveSettings saves settings from the settings form.
func (s *Server) handleSaveSettings(c *gin.Context) {
	ctx := c.Request.Context()
	autoQueueMode, autoQueueModeSet := library.AutoQueueOff, false
	if _, ok := c.GetPostForm("sync_auto_queue_mode_sent"); ok {
		var valid bool
		autoQueueMode, valid = library.ParseAutoQueueMode(c.PostForm("sync_auto_queue_mode"))
		if !valid {
			c.String(http.StatusBadRequest, "invalid auto-queue mode")
			return
		}
		autoQueueModeSet = true
	} else if _, ok := c.GetPostForm("sync_auto_queue_new_sent"); ok {
		autoQueueModeSet = true
		if c.PostForm("sync_auto_queue_new") == "true" {
			autoQueueMode = library.AutoQueueMissing
		}
	}
	restartRequired := false

	setSetting := func(key, value string) bool {
		current, _ := s.db.GetSetting(ctx, key)
		if strings.TrimSpace(current) == value {
			return false
		}
		if err := s.db.SetSetting(ctx, key, value); err != nil {
			webLog.Error().Err(err).Str("key", key).Msg("failed to persist setting")
			return false
		}
		return true
	}

	// Sync settings apply live via the scheduler — no restart needed. The
	// schedule and enabled flag are coupled (enabled gates whether the cron
	// entry exists), so reapply the effective schedule whenever either moves.
	scheduleChanged := false
	if _, ok := c.GetPostForm("sync_schedule_sent"); ok {
		schedule := strings.TrimSpace(c.PostForm("sync_schedule"))
		if setSetting("sync_schedule", schedule) {
			scheduleChanged = true
		}
	}
	if _, ok := c.GetPostForm("sync_enabled_sent"); ok {
		enabled := c.PostForm("sync_enabled") == "true"
		if setSetting("sync_enabled", strconv.FormatBool(enabled)) {
			scheduleChanged = true
		}
	}
	if autoQueueModeSet {
		changed := setSetting(library.SettingKeyAutoQueueMode, string(autoQueueMode))
		_ = setSetting(library.SettingKeyAutoQueueNewBooks, strconv.FormatBool(autoQueueMode == library.AutoQueueMissing))
		if changed || s.autoQueueMode(ctx) == autoQueueMode {
			if s.sched != nil {
				s.sched.SetAutoQueueMode(autoQueueMode)
			}
		}
	}
	if mode := strings.TrimSpace(c.PostForm("sync_mode")); mode != "" {
		if setSetting("sync_mode", mode) && s.sched != nil {
			s.sched.SetSyncMode(mode)
		}
	}
	if raw := strings.TrimSpace(c.PostForm("coverage_basis")); raw != "" {
		basis := library.CoverageBasisAll
		if raw == library.CoverageBasisAvailable {
			basis = raw
		}
		_ = setSetting(library.SettingKeyCoverageBasis, basis)
	}
	if scheduleChanged && s.sched != nil {
		enabled := s.settingBool(ctx, "sync_enabled", true)
		schedule := strings.TrimSpace(s.settingString(ctx, "sync_schedule", ""))
		applied := ""
		if enabled {
			applied = schedule
		}
		if err := s.sched.SetSyncSchedule(applied); err != nil {
			webLog.Error().Err(err).Str("schedule", applied).Msg("failed to apply sync schedule live")
		}
	}
	if raw := c.PostForm("output_format"); raw != "" {
		// Normalize and reject anything that isn't a supported format so we
		// never persist a value the runtime will silently ignore.
		format := strings.ToLower(strings.TrimSpace(raw))
		if format != "m4b" && format != "mp3" {
			webLog.Warn().Str("value", raw).Msg("ignoring invalid output_format")
		} else {
			current, _ := s.db.GetSetting(ctx, "output_format")
			if strings.TrimSpace(current) == format {
				s.downloads.SetOutputFormat(format)
			} else if err := s.db.SetSetting(ctx, "output_format", format); err != nil {
				webLog.Error().Err(err).Str("key", "output_format").Msg("failed to persist setting")
			} else {
				s.downloads.SetOutputFormat(format)
			}
		}
	}
	if _, ok := c.GetPostForm("download_concurrency"); ok {
		if setSetting("download_concurrency", strings.TrimSpace(c.PostForm("download_concurrency"))) {
			restartRequired = true
		}
	}
	if _, ok := c.GetPostForm("decrypt_concurrency"); ok {
		if setSetting("decrypt_concurrency", strings.TrimSpace(c.PostForm("decrypt_concurrency"))) {
			restartRequired = true
		}
	}
	if _, ok := c.GetPostForm("process_concurrency"); ok {
		if setSetting("process_concurrency", strings.TrimSpace(c.PostForm("process_concurrency"))) {
			restartRequired = true
		}
	}

	if _, ok := c.GetPostForm("author_dir_template"); ok {
		_ = setSetting(organizer.SettingKeyAuthorDirTemplate, strings.TrimSpace(c.PostForm("author_dir_template")))
	}
	if _, ok := c.GetPostForm("book_dir_template"); ok {
		_ = setSetting(organizer.SettingKeyBookDirTemplate, strings.TrimSpace(c.PostForm("book_dir_template")))
	}
	if _, ok := c.GetPostForm("file_name_template"); ok {
		_ = setSetting(organizer.SettingKeyFileNameTemplate, strings.TrimSpace(c.PostForm("file_name_template")))
	}
	authorTpl := s.settingString(ctx, organizer.SettingKeyAuthorDirTemplate, organizer.DefaultAuthorDirTemplate)
	bookTpl := s.settingString(ctx, organizer.SettingKeyBookDirTemplate, organizer.DefaultBookDirTemplate)
	fileTpl := s.settingString(ctx, organizer.SettingKeyFileNameTemplate, organizer.DefaultFileNameTemplate)
	s.organizer.SetNamingTemplates(authorTpl, bookTpl, fileTpl)

	// Boolean toggles: the hidden *_sent field tells us the field was present
	// in the form, so unchecked = false rather than absent.
	if _, ok := c.GetPostForm("embed_cover_sent"); ok {
		v := c.PostForm("embed_cover") == "true"
		_ = setSetting("embed_cover", fmt.Sprintf("%t", v))
		s.downloads.SetEmbedCover(v)
		s.organizer.SetEmbedCover(v)
	}
	if _, ok := c.GetPostForm("chapter_file_sent"); ok {
		v := c.PostForm("chapter_file") == "true"
		_ = setSetting("chapter_file", fmt.Sprintf("%t", v))
		s.organizer.SetChapterFile(v)
	}
	if _, ok := c.GetPostForm("plexmatch_file_sent"); ok {
		v := c.PostForm("plexmatch_file") == "true"
		_ = setSetting("plexmatch_file", fmt.Sprintf("%t", v))
		s.organizer.SetPlexMatchFile(v)
	}

	if level := c.PostForm("log_level"); level != "" {
		_ = setSetting("log_level", level)
		logging.SetLevel(level)
	}
	if _, ok := c.GetPostForm("log_file_enabled_sent"); ok {
		enabled := c.PostForm("log_file_enabled") == "true"
		if setSetting("log_file_enabled", strconv.FormatBool(enabled)) {
			restartRequired = true
		}
	}
	if _, ok := c.GetPostForm("log_file_path"); ok {
		if setSetting("log_file_path", strings.TrimSpace(c.PostForm("log_file_path"))) {
			restartRequired = true
		}
	}
	if _, ok := c.GetPostForm("log_file_max_size_mb"); ok {
		raw := strings.TrimSpace(c.PostForm("log_file_max_size_mb"))
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if setSetting("log_file_max_size_mb", strconv.Itoa(n)) {
				restartRequired = true
			}
		} else {
			webLog.Warn().Str("value", raw).Msg("ignoring invalid log_file_max_size_mb")
		}
	}
	if _, ok := c.GetPostForm("log_file_max_backups"); ok {
		raw := strings.TrimSpace(c.PostForm("log_file_max_backups"))
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if setSetting("log_file_max_backups", strconv.Itoa(n)) {
				restartRequired = true
			}
		} else {
			webLog.Warn().Str("value", raw).Msg("ignoring invalid log_file_max_backups")
		}
	}
	if _, ok := c.GetPostForm("log_file_max_age_days"); ok {
		raw := strings.TrimSpace(c.PostForm("log_file_max_age_days"))
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if setSetting("log_file_max_age_days", strconv.Itoa(n)) {
				restartRequired = true
			}
		} else {
			webLog.Warn().Str("value", raw).Msg("ignoring invalid log_file_max_age_days")
		}
	}
	if _, ok := c.GetPostForm("log_file_compress_sent"); ok {
		enabled := c.PostForm("log_file_compress") == "true"
		if setSetting("log_file_compress", strconv.FormatBool(enabled)) {
			restartRequired = true
		}
	}

	if c.GetHeader("HX-Request") == "true" {
		msg := "Settings saved"
		if restartRequired {
			msg = "Settings saved. Some changes need a restart to take effect."
		}
		c.HTML(http.StatusOK, "settings_saved.html", gin.H{"Message": msg, "RestartRequired": restartRequired})
		return
	}
	c.Redirect(http.StatusSeeOther, "/settings")
}

// removeBookPath deletes the stored book path regardless of whether it points
// to a single file or a directory of chapter files. It also removes the parent
// directory when it becomes empty (but never removes the library root).
func (s *Server) removeBookPath(path string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}

	fi, err := os.Stat(path)
	if err != nil {
		if !os.IsNotExist(err) {
			webLog.Warn().Err(err).Str("path", path).Msg("failed to stat old book path")
		}
		return
	}

	if fi.IsDir() {
		if err := os.RemoveAll(path); err != nil && !os.IsNotExist(err) {
			webLog.Warn().Err(err).Str("path", path).Msg("failed to remove old book directory")
			return
		}
	} else {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			webLog.Warn().Err(err).Str("path", path).Msg("failed to remove old book file")
			return
		}
	}

	parentDir := filepath.Dir(filepath.Clean(path))
	rootDir := filepath.Clean(s.audiobooksPath)
	if parentDir == "" || parentDir == rootDir {
		return
	}
	entries, err := os.ReadDir(parentDir)
	if err == nil && len(entries) == 0 {
		if err := os.Remove(parentDir); err != nil {
			webLog.Warn().Err(err).Str("path", parentDir).Msg("failed to remove empty directory")
		} else {
			webLog.Info().Str("path", parentDir).Msg("removed empty directory")
		}
	}
}

// handleRestart requests process shutdown so the container/service can restart it.
func (s *Server) handleRestart(c *gin.Context) {
	go func() {
		time.Sleep(300 * time.Millisecond)
		proc, err := os.FindProcess(os.Getpid())
		if err != nil {
			webLog.Error().Err(err).Msg("restart failed: could not find current process")
			return
		}
		if err := proc.Signal(syscall.SIGTERM); err != nil {
			webLog.Warn().Err(err).Msg("restart SIGTERM failed, attempting interrupt")
			_ = proc.Signal(os.Interrupt)
		}
	}()

	if c.GetHeader("HX-Request") == "true" {
		c.HTML(http.StatusOK, "settings_saved.html", gin.H{"Message": "Restarting service..."})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "Restarting service"})
}

// handleDBBackup streams a SQLite database backup as a downloadable file.
// For PostgreSQL this is not supported.
func (s *Server) handleDBBackup(c *gin.Context) {
	dbPath := filepath.Join(s.configPath, "audible.db")
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Database backup is only available for SQLite"})
		return
	}

	ts := time.Now().Format("20060102-150405")
	filename := fmt.Sprintf("audible-backup-%s.db", ts)

	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	c.Header("Content-Type", "application/x-sqlite3")
	c.File(dbPath)
}

// handleDBRestore replaces the live SQLite database with an uploaded backup.
//
// The flow: validate upload is a real SQLite file with integrity_check passing
// and the schema_migrations table present, write it to a temp path, stop the
// pipeline, close the DB handle, rename the current DB aside as a pre-restore
// safety copy, move the uploaded file into place, then SIGTERM ourselves so
// the process supervisor brings us back with the new file. Restart-on-exit is
// the same pattern handleRestart uses — re-opening the DB in-process would
// require rewiring every cached handle held by sync/downloads/scheduler.
func (s *Server) handleDBRestore(c *gin.Context) {
	dbPath := filepath.Join(s.configPath, "audible.db")
	// dbPath may or may not exist: it's absent on a fresh install where the
	// user is restoring from the setup wizard. We just need configPath itself
	// to be writable — SQLite (modernc) creates the file on first open.

	fileHeader, err := c.FormFile("backup")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing backup file: " + err.Error()})
		return
	}
	// 2 GiB ceiling — backups are typically a few MB to low hundreds of MB.
	const maxRestoreBytes = 2 << 30
	if fileHeader.Size > maxRestoreBytes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "backup file is too large"})
		return
	}

	tmpPath := dbPath + ".restore-upload"
	if err := c.SaveUploadedFile(fileHeader, tmpPath); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save upload: " + err.Error()})
		return
	}
	// On any failure path below, remove the staged upload.
	cleanupTmp := func() { _ = os.Remove(tmpPath) }

	if err := validateSQLiteBackup(tmpPath); err != nil {
		cleanupTmp()
		webLog.Warn().Err(err).Msg("db restore: upload rejected")
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid backup: " + err.Error()})
		return
	}

	webLog.Warn().Msg("db restore: stopping all pipeline workers")
	s.downloads.StopAndWait()

	// Close the live DB so SQLite releases the file (Windows can't rename
	// open files). After this point we must SIGTERM regardless — the
	// in-process handle is unusable.
	if err := s.db.Close(); err != nil {
		webLog.Warn().Err(err).Msg("db restore: error closing live db (continuing)")
	}

	ts := time.Now().Format("20060102-150405")
	safetyPath := dbPath + ".pre-restore-" + ts

	// Move the live DB aside as a safety backup. WAL/SHM sidecars must
	// move with it — leaving them next to a different .db would corrupt
	// the restored database on first open. On a fresh install dbPath may
	// not exist yet; that's fine, just skip the move.
	hadLiveDB := false
	if _, statErr := os.Stat(dbPath); statErr == nil {
		hadLiveDB = true
		if err := os.Rename(dbPath, safetyPath); err != nil {
			cleanupTmp()
			webLog.Error().Err(err).Msg("db restore: failed to move current db aside — restart to recover")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to set aside current database: " + err.Error()})
			s.scheduleRestart()
			return
		}
		for _, ext := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(dbPath + ext); err == nil {
				_ = os.Rename(dbPath+ext, safetyPath+ext)
			}
		}
	}

	if err := os.Rename(tmpPath, dbPath); err != nil {
		// Rollback: put the safety copy back so the next start is healthy.
		if hadLiveDB {
			_ = os.Rename(safetyPath, dbPath)
			for _, ext := range []string{"-wal", "-shm"} {
				_ = os.Rename(safetyPath+ext, dbPath+ext)
			}
		}
		cleanupTmp()
		webLog.Error().Err(err).Msg("db restore: failed to install uploaded db, rolled back")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to install uploaded database: " + err.Error()})
		s.scheduleRestart()
		return
	}

	webLog.Info().Str("safety_backup", safetyPath).Msg("db restore: complete, restarting service")
	s.scheduleRestart()

	if c.GetHeader("HX-Request") == "true" {
		c.HTML(http.StatusOK, "settings_saved.html", gin.H{"Message": "Database restored. Restarting service..."})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "Database restored, restarting service", "safety_backup": filepath.Base(safetyPath)})
}

// scheduleRestart fires SIGTERM after a short delay so the in-flight response
// can finish. Mirrors handleRestart's restart trigger.
func (s *Server) scheduleRestart() {
	go func() {
		time.Sleep(500 * time.Millisecond)
		proc, err := os.FindProcess(os.Getpid())
		if err != nil {
			webLog.Error().Err(err).Msg("restart failed: could not find current process")
			return
		}
		if err := proc.Signal(syscall.SIGTERM); err != nil {
			webLog.Warn().Err(err).Msg("restart SIGTERM failed, attempting interrupt")
			_ = proc.Signal(os.Interrupt)
		}
	}()
}

// validateSQLiteBackup opens path read-only and confirms it's a real SQLite
// database with our migration table present and PRAGMA integrity_check OK.
// The migration table check rejects unrelated SQLite files (someone else's
// browser history, an empty db, etc.) before we replace the live database.
func validateSQLiteBackup(path string) error {
	db, err := sql.Open("sqlite", path+"?mode=ro&_pragma=journal_mode%3DDELETE")
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		return fmt.Errorf("not a valid SQLite file: %w", err)
	}
	var integrity string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil {
		return fmt.Errorf("integrity check failed: %w", err)
	}
	if !strings.EqualFold(integrity, "ok") {
		return fmt.Errorf("integrity check returned %q", integrity)
	}
	var name string
	err = db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).Scan(&name)
	if err != nil {
		return fmt.Errorf("not an audplexus database (missing schema_migrations table)")
	}
	return nil
}

// handleFactoryReset wipes all data from the database and re-runs migrations.
func (s *Server) handleFactoryReset(c *gin.Context) {
	ctx := c.Request.Context()

	// Fully stop the pipeline — cancel in-flight downloads/decrypts and wait for workers to exit.
	webLog.Warn().Msg("factory reset: stopping all pipeline workers")
	s.downloads.StopAndWait()

	if err := s.db.Reset(ctx); err != nil {
		webLog.Error().Err(err).Msg("factory reset failed")
		s.downloads.Start(context.Background())
		if c.GetHeader("HX-Request") == "true" {
			c.HTML(http.StatusOK, "settings_saved.html", gin.H{"Message": "Reset failed: " + err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// Purge the downloads (cache) folder contents.
	s.purgeDirectory(s.downloadsPath)

	// Remove credentials file so the user must re-authenticate.
	if err := os.Remove(s.credPath); err != nil && !os.IsNotExist(err) {
		webLog.Warn().Err(err).Str("path", s.credPath).Msg("factory reset: failed to remove credentials")
	} else {
		webLog.Info().Msg("factory reset: credentials file removed")
	}
	s.audible.SetCredentials(nil)

	// Re-run migrations to ensure schema is intact (idempotent).
	if err := s.db.Migrate(); err != nil {
		webLog.Error().Err(err).Msg("post-reset migration failed")
	}

	// db.Reset() wiped the audible_accounts table — drop the in-memory clients
	// so a fresh connect starts clean.
	s.reloadAccounts(ctx)

	// Restart the download pipeline with a fresh context.
	s.downloads.Start(context.Background())
	webLog.Info().Msg("factory reset complete — database wiped, downloads cleared, credentials removed, pipeline restarted")

	// db.Reset() truncated the persisted onboarded flag along with
	// every other setting. The in-memory mirror needs to follow so the
	// firstRunGate sees first-run state on the next request.
	s.onboarded.Store(false)

	// firstRunGate will already redirect to /setup on the next page hit.
	// Send the user there explicitly so the flow is obvious.
	if c.GetHeader("HX-Request") == "true" {
		c.Header("HX-Redirect", "/setup")
		c.HTML(http.StatusOK, "settings_saved.html", gin.H{"Message": "Factory reset complete. Redirecting to setup…"})
		return
	}
	c.Redirect(http.StatusSeeOther, "/setup")
}

// purgeDirectory removes all files and subdirectories inside dir, but keeps dir itself.
func (s *Server) purgeDirectory(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		webLog.Warn().Err(err).Str("path", dir).Msg("factory reset: failed to read directory")
		return
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if err := os.RemoveAll(p); err != nil {
			webLog.Warn().Err(err).Str("path", p).Msg("factory reset: failed to remove")
		}
	}
	webLog.Info().Str("path", dir).Msg("factory reset: directory purged")
}

func (s *Server) authBaseData(ctx context.Context) gin.H {
	plexURL, _ := s.db.GetSetting(ctx, "plex_url")
	plexToken, _ := s.db.GetSetting(ctx, "plex_token")
	plexSectionID, _ := s.db.GetSetting(ctx, "plex_section_id")
	plexSectionTitle, _ := s.db.GetSetting(ctx, "plex_section_title")

	plexConfigured := plexURL != "" && plexToken != ""
	plexSectionConfigured := strings.TrimSpace(plexSectionID) != ""

	mediaServerType := mediaserver.Resolve(ctx, s.db)
	mediaServerLabelKey, mediaServerDisplay := mediaServerLabel(mediaServerType)
	currentMarketplace := "us"
	if storedMarketplace, _ := s.db.GetSetting(ctx, "audible_marketplace"); strings.TrimSpace(storedMarketplace) != "" {
		currentMarketplace = strings.TrimSpace(storedMarketplace)
	} else if creds := s.audible.GetCredentials(); creds != nil && creds.Marketplace != "" {
		currentMarketplace = creds.Marketplace
	}

	accounts := s.accountsForView(ctx)
	authenticated := false
	if s.accounts != nil {
		authenticated = s.accounts.IsAuthenticated()
	} else if s.audible != nil {
		authenticated = s.audible.IsAuthenticated()
	}

	data := gin.H{
		"Authenticated":         authenticated,
		"Accounts":              accounts,
		"AccountCount":          len(accounts),
		"MultiAccount":          len(accounts) > 1,
		"PlexURL":               plexURL,
		"PlexTokenSet":          plexToken != "",
		"PlexConfigured":        plexConfigured,
		"PlexSectionID":         plexSectionID,
		"PlexSectionTitle":      plexSectionTitle,
		"PlexSectionConfigured": plexSectionConfigured,
		"MediaServerType":       mediaServerLabelKey,
		"MediaServerDisplay":    mediaServerDisplay,
		"Marketplaces":          audible.AllMarketplaces(),
		"CurrentMarketplace":    currentMarketplace,
	}

	if plexToken != "" {
		servers, err := s.plexListServerOptions(ctx, plexToken)
		if err != nil {
			webLog.Warn().Err(err).Msg("could not fetch Plex server list from plex.tv resources API")
		} else if len(servers) > 0 {
			data["PlexServers"] = servers
		}
	}

	if plexConfigured {
		sections, err := s.plexListSections(ctx, plexURL, plexToken)
		if err == nil && len(sections) > 0 {
			data["PlexSections"] = sections
		}
	}

	return data
}

func (s *Server) renderAuthPage(c *gin.Context, status int, extra gin.H) {
	ctx := c.Request.Context()
	data := s.settingsPageData(ctx)
	data["FocusSection"] = "auth"
	for k, v := range extra {
		data[k] = v
	}
	data["Page"] = "settings"
	c.HTML(status, "settings.html", s.withSidebar(c, data))
}

// handleAudibleMarketplaceSelect updates the preferred Audible marketplace.
func (s *Server) handleAudibleMarketplaceSelect(c *gin.Context) {
	ctx := c.Request.Context()
	mp := strings.ToLower(strings.TrimSpace(c.PostForm("marketplace")))
	if mp == "" {
		s.renderAuthPage(c, http.StatusBadRequest, gin.H{"Error": "Select an Audible region."})
		return
	}
	market, ok := audible.GetMarketplace(mp)
	if !ok {
		s.renderAuthPage(c, http.StatusBadRequest, gin.H{"Error": "Unknown Audible region selected."})
		return
	}

	s.audible.SetMarketplace(market)
	if err := s.db.SetSetting(ctx, "audible_marketplace", mp); err != nil {
		s.renderAuthPage(c, http.StatusInternalServerError, gin.H{"Error": "Failed to save Audible region: " + err.Error()})
		return
	}
	// Reflect the region onto the primary account row (multi-account source of
	// truth) so a later re-auth uses the right marketplace.
	if id := s.ensurePrimaryAccount(ctx); id != "" {
		if acct, _ := s.db.GetAudibleAccount(ctx, id); acct != nil {
			acct.Marketplace = mp
			_ = s.db.UpdateAudibleAccount(ctx, acct)
			s.reloadAccounts(ctx)
		}
	}

	s.renderAuthPage(c, http.StatusOK, gin.H{
		"Success": "Audible region updated to " + strings.ToUpper(mp) + ".",
	})
}

// handleAuthStart generates an OAuth URL and shows it to the user. Account-
// scoped: operates on the account identified by account_id (or the primary
// account for the legacy single-account forms that omit it). If no account row
// exists yet (very first connect during setup), it creates one.
func (s *Server) handleAuthStart(c *gin.Context) {
	profile, err := parseRegistrationProfile(c.PostForm("device_profile"))
	if err != nil {
		s.renderAuthPage(c, http.StatusBadRequest, gin.H{"Error": err.Error()})
		return
	}
	ctx := c.Request.Context()
	mp := strings.ToLower(strings.TrimSpace(c.PostForm("marketplace")))
	if mp == "" {
		mp, _ = s.db.GetSetting(ctx, "audible_marketplace")
		mp = strings.ToLower(strings.TrimSpace(mp))
	}
	if mp == "" {
		mp = "us"
	}

	accountID := s.resolveAccountID(c)
	if accountID == "" {
		// First-ever connect (fresh install, no synthesized row): create the
		// primary account now so the callback has somewhere to store creds.
		account := &database.AudibleAccount{
			ID:          library.NewAccountID(),
			DisplayName: "Audible Account",
			Marketplace: mp,
			Enabled:     true,
		}
		if err := s.db.CreateAudibleAccount(ctx, account); err != nil {
			s.renderAuthPage(c, http.StatusInternalServerError, gin.H{"Error": "Failed to create account: " + err.Error()})
			return
		}
		_ = s.db.SetSetting(ctx, "audible_marketplace", mp)
		s.reloadAccounts(ctx)
		accountID = account.ID
	} else if acct, _ := s.db.GetAudibleAccount(ctx, accountID); acct != nil && acct.Marketplace != mp {
		// Honor a region change made in the same form submission.
		acct.Marketplace = mp
		_ = s.db.UpdateAudibleAccount(ctx, acct)
	}

	webLog.Info().Str("account_id", accountID).Str("marketplace", mp).Msg("auth URL generated")
	s.startAuthForAccount(c, accountID, mp, profile)
}

// handleAuthCallback receives the authorization code (via GET redirect from Amazon
// or POST form) and completes authentication.
func (s *Server) handleAuthCallback(c *gin.Context) {
	// Extract authorization code: try query param first (GET redirect), then form (POST fallback)
	code := c.Query("openid.oa2.authorization_code")
	if code == "" {
		// Legacy POST flow: user pasted a full redirect URL
		if redirectURL := c.PostForm("redirect_url"); redirectURL != "" {
			var err error
			code, err = audible.HandleAuthRedirect(redirectURL)
			if err != nil {
				webLog.Error().Err(err).Msg("failed to parse redirect URL")
				s.renderAuthPage(c, http.StatusBadRequest, gin.H{
					"Error": "Invalid redirect URL: " + err.Error(),
				})
				return
			}
		}
	}

	if code == "" {
		s.renderAuthPage(c, http.StatusBadRequest, gin.H{
			"Error": "No authorization code received. Please try again.",
		})
		return
	}

	webLog.Info().Msg("authorization code received, registering device")

	ctx := c.Request.Context()
	accountID := s.resolveAccountID(c)
	if accountID == "" {
		s.renderAuthPage(c, http.StatusBadRequest, gin.H{
			"Error": "No account to authenticate. Please restart the connect flow.",
		})
		return
	}

	// Build a client scoped to the account's marketplace. Authenticate uses the
	// code_verifier/device_serial carried in the form, so a fresh client (no
	// retained OAuth state) is sufficient.
	acct, _ := s.db.GetAudibleAccount(ctx, accountID)
	mp := audible.MarketplaceUS
	if acct != nil {
		if found, ok := audible.GetMarketplace(acct.Marketplace); ok {
			mp = found
		}
	}
	registration, err := s.registrationForCallback(c, accountID)
	if err != nil {
		s.renderAuthPage(c, http.StatusBadRequest, gin.H{"Error": err.Error()})
		return
	}
	registration.AuthorizationCode = code
	client := audible.NewClient(mp)
	if err := client.Authenticate(ctx, registration); err != nil {
		webLog.Error().Err(err).Msg("authentication failed")
		s.renderAuthPage(c, http.StatusInternalServerError, gin.H{
			"Error": "Authentication failed: " + err.Error(),
		})
		return
	}

	// Persist credentials to the account row (source of truth for the client
	// set) and reload so the new client goes live immediately.
	if err := s.persistAccountCredentials(ctx, accountID, client); err != nil {
		webLog.Error().Err(err).Str("account_id", accountID).Msg("failed to persist account credentials")
		s.renderAuthPage(c, http.StatusInternalServerError, gin.H{
			"Error": "Authenticated, but failed to save credentials: " + err.Error(),
		})
		return
	}

	// No plaintext credentials.json mirror: the encrypted DB row is the only
	// copy of fresh tokens. A legacy credentials.json (pre-multi-account) is
	// still read once by first-boot synthesis, but never written anew.

	webLog.Info().Str("account_id", accountID).Msg("authentication successful")

	// If the user is still in onboarding, bounce back into the wizard at
	// the Destinations step rather than dropping them on Settings — the
	// wizard is what kicked them out to Amazon in the first place.
	if s.isFirstRun(ctx) {
		c.Redirect(http.StatusSeeOther, "/setup?step=2")
		return
	}

	s.renderAuthPage(c, http.StatusOK, gin.H{
		"Authenticated": true,
		"Success":       "Successfully authenticated with Audible!",
	})
}

// handleRedownload deletes the old file/folder and re-queues the book for download.
func (s *Server) handleRedownload(c *gin.Context) {
	ctx := c.Request.Context()
	asin := strings.TrimSpace(c.Param("asin"))
	if asin == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing ASIN"})
		return
	}

	// Get the book from database
	book, err := s.db.GetBookByASIN(ctx, asin)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "book not found: " + err.Error()})
		return
	}

	// Delete the old file or directory tree if it exists.
	s.removeBookPath(book.FilePath)

	// Reset book status to "new" so it can be re-downloaded
	book.Status = database.BookStatusNew
	book.FilePath = ""
	book.FileSize = 0
	if err := s.db.UpsertBook(ctx, book); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to reset book: " + err.Error()})
		return
	}

	// Queue the book for download (high priority for redownloads)
	if _, err := s.downloads.QueueBook(ctx, book.ID, book.ASIN, 100); err != nil {
		webLog.Warn().Err(err).Str("asin", asin).Msg("failed to queue book for redownload")
		// Don't fail - the book is reset and can be queued manually
	}

	webLog.Info().Str("asin", asin).Str("title", book.Title).Msg("book reset for redownload")

	if c.GetHeader("HX-Request") == "true" {
		c.HTML(http.StatusOK, "settings_saved.html", gin.H{
			"Message": fmt.Sprintf("Book '%s' has been queued for redownload", book.Title),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": fmt.Sprintf("Book '%s' has been queued for redownload", book.Title),
	})
}

// handleResyncMetadata re-fetches book metadata from audnexus and updates the
// DB row in place. Cover URL, description, narrator, publisher, series, etc.
// get refreshed without touching the local file. Status is unchanged.
func (s *Server) handleResyncMetadata(c *gin.Context) {
	ctx := c.Request.Context()
	id, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid book id"})
		return
	}

	book, err := s.db.GetBook(ctx, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "book not found: " + err.Error()})
		return
	}

	enriched, err := s.audnexus.EnrichMetadata(ctx, book)
	if err != nil {
		webLog.Warn().Err(err).Str("asin", book.ASIN).Msg("resync metadata: audnexus enrichment failed")
		if c.GetHeader("HX-Request") == "true" {
			c.HTML(http.StatusBadGateway, "settings_saved.html", gin.H{
				"Message": "Could not refresh metadata: " + err.Error(),
			})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	if v := enriched.Title(); v != "" {
		book.Title = v
	}
	if v := enriched.Author(); v != "" {
		book.Author = v
	}
	if v := enriched.Narrator(); v != "" {
		book.Narrator = v
	}
	if v := enriched.Publisher(); v != "" {
		book.Publisher = v
	}
	if v := enriched.Description(); v != "" {
		book.Description = v
	}
	if v := enriched.CoverURL(); v != "" {
		book.CoverURL = v
	}
	if v := enriched.Series(); v != "" {
		book.Series = v
	}
	if v := enriched.SeriesPosition(); v != "" {
		book.SeriesPosition = v
	}
	if v := enriched.Language(); v != "" {
		book.Language = v
	}

	if err := s.db.UpsertBook(ctx, book); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save book: " + err.Error()})
		return
	}
	webLog.Info().Str("asin", book.ASIN).Str("title", book.Title).Msg("book metadata resynced")

	if c.GetHeader("HX-Request") == "true" {
		c.HTML(http.StatusOK, "settings_saved.html", gin.H{
			"Message": fmt.Sprintf("Metadata refreshed for '%s'", book.Title),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": fmt.Sprintf("Metadata refreshed for '%s'", book.Title),
	})
}

// handleDeleteBookMedia deletes a book's local media and resets it to "new"
// without deleting the book metadata row.
func (s *Server) handleDeleteBookMedia(c *gin.Context) {
	ctx := c.Request.Context()

	id, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid book id"})
		return
	}

	book, err := s.db.GetBook(ctx, id)
	if err != nil || book == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "book not found"})
		return
	}

	// Remove local media path if present, then reset state.
	s.removeBookPath(book.FilePath)
	book.Status = database.BookStatusNew
	book.FilePath = ""
	book.FileSize = 0

	if err := s.db.UpsertBook(ctx, book); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to reset book: " + err.Error()})
		return
	}

	autoQueueNew := s.autoQueueMode(ctx) == library.AutoQueueMissing
	queued := false
	if autoQueueNew {
		var err error
		queued, err = s.downloads.QueueAutomaticBook(ctx, book.ID, book.ASIN, 100)
		if err != nil {
			webLog.Warn().Err(err).Int64("book_id", book.ID).Str("asin", book.ASIN).Msg("failed to auto-queue book after delete-media reset")
		}
	}
	if latest, err := s.db.GetBook(ctx, book.ID); err == nil && latest != nil {
		book = latest
	}

	msg := fmt.Sprintf("Deleted files and reset '%s' to new", book.Title)
	if queued {
		msg += "; redownload queued immediately"
	}
	if c.Query("view") == "row" {
		presence := s.computeBookPresence(ctx, []database.Book{*book})
		_, rowAccounts := s.libraryAccountData(ctx, []database.Book{*book})
		c.HTML(http.StatusOK, "library_row.html", gin.H{
			"Book":       book,
			"BookAction": buildLibraryBookActions([]database.Book{*book}, autoQueueNew)[book.ID],
			"Presence":   presence[book.ID],
			"Accounts":   rowAccounts[book.ID],
		})
		return
	}
	if c.Query("view") == "modal" {
		folderPath, files := buildBookFileDetails(book.FilePath)
		c.HTML(http.StatusOK, "book_detail_panel.html", gin.H{
			"Book":           book,
			"Page":           "library",
			"BookFolderPath": folderPath,
			"BookFiles":      files,
			"BookFileCount":  len(files),
			"BookAction":     buildLibraryBookActions([]database.Book{*book}, autoQueueNew)[book.ID],
			"Message":        msg,
		})
		return
	}

	if c.GetHeader("HX-Request") == "true" {
		c.HTML(http.StatusOK, "settings_saved.html", gin.H{"Message": msg})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "message": msg})
}

// handleConvertBook converts an existing book between single-file m4b and
// chapter-split mp3 layouts in place.
func (s *Server) handleConvertBook(c *gin.Context) {
	// Convert is a long-running operation; detach from the HTTP request
	// context so navigating away or closing the tab doesn't cancel the
	// in-flight transcode. The user can still abort via the Cancel
	// button which talks to a separate cancel endpoint.
	ctx := context.Background()

	id, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid book id"})
		return
	}

	target := strings.TrimSpace(c.PostForm("format"))
	if target == "" {
		target = strings.TrimSpace(c.Query("format"))
	}
	if target == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing target format"})
		return
	}

	if err := s.downloads.ConvertBook(ctx, id, target); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, library.ErrConvertInProgress) {
			status = http.StatusConflict
		}
		webLog.Error().Err(err).Int64("book_id", id).Str("target", target).Msg("convert failed")
		if c.GetHeader("HX-Request") == "true" {
			c.HTML(status, "settings_saved.html", gin.H{"Message": "Convert failed: " + err.Error()})
			return
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}

	if c.GetHeader("HX-Request") == "true" {
		c.HTML(http.StatusOK, "settings_saved.html", gin.H{"Message": fmt.Sprintf("Converted to %s", target)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "format": target})
}

// reorgMove is one book's dry-run reorganize outcome: where it lives now and
// where the current naming templates would place it. Prefix holds the shared
// leading directory of both paths so the UI can de-emphasize it and highlight
// only the parts that actually change.
type reorgMove struct {
	BookID   int64  `json:"-"`
	Title    string `json:"title"`
	Author   string `json:"author"`
	ASIN     string `json:"asin"`
	From     string `json:"from"`
	To       string `json:"to"`
	Prefix   string `json:"-"`
	FromRest string `json:"-"`
	ToRest   string `json:"-"`
}

// reorgPlanSummary aggregates the dry-run evaluation across the library.
type reorgPlanSummary struct {
	Moves     []reorgMove
	Unchanged int
	Missing   int
	Total     int
}

// commonDirPrefix returns the longest shared leading directory of two paths
// (including the trailing separator), or "" if they diverge immediately.
func commonDirPrefix(a, b string) string {
	max := len(a)
	if len(b) < max {
		max = len(b)
	}
	last := 0
	for i := 0; i < max; i++ {
		if a[i] != b[i] {
			break
		}
		if a[i] == '/' || a[i] == '\\' {
			last = i + 1
		}
	}
	return a[:last]
}

// buildReorganizePlans evaluates every complete book against the current
// naming templates without moving anything. It enriches naming metadata from
// audnexus the same way the move stage does (tolerating lookup failures), so
// the preview and the real reorganize always agree on destinations.
func (s *Server) buildReorganizePlans(ctx context.Context) (*reorgPlanSummary, error) {
	status := database.BookStatusComplete
	books, _, err := s.db.ListBooks(ctx, database.BookFilter{Status: &status})
	if err != nil {
		return nil, err
	}

	sum := &reorgPlanSummary{Total: len(books)}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)

	for i := range books {
		b := &books[i]
		if strings.TrimSpace(b.FilePath) == "" {
			sum.Missing++
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(b *database.Book) {
			defer wg.Done()
			defer func() { <-sem }()

			// Naming-relevant enrichment matches the pipeline's prefetch:
			// audnexus book data is preferred, DB record is the fallback
			// when the lookup fails (same fallback the move stage uses).
			enriched := &audnexus.EnrichedBook{Book: b}
			if anBook, anErr := s.audnexus.GetBook(ctx, b.ASIN); anErr == nil {
				enriched.AudnexusBook = anBook
			}

			plan, planErr := s.organizer.PlanReorganize(b, enriched)
			mu.Lock()
			defer mu.Unlock()
			if planErr != nil {
				sum.Missing++
				return
			}
			if !plan.Changed {
				sum.Unchanged++
				return
			}
			prefix := commonDirPrefix(plan.SourcePath, plan.TargetPath)
			sum.Moves = append(sum.Moves, reorgMove{
				BookID:   b.ID,
				Title:    b.Title,
				Author:   b.Author,
				ASIN:     b.ASIN,
				From:     plan.SourcePath,
				To:       plan.TargetPath,
				Prefix:   prefix,
				FromRest: plan.SourcePath[len(prefix):],
				ToRest:   plan.TargetPath[len(prefix):],
			})
		}(b)
	}
	wg.Wait()

	sort.Slice(sum.Moves, func(i, j int) bool {
		if sum.Moves[i].Author != sum.Moves[j].Author {
			return sum.Moves[i].Author < sum.Moves[j].Author
		}
		return sum.Moves[i].Title < sum.Moves[j].Title
	})
	return sum, nil
}

// handleReorganizePreview is the dry-run half of the reorganize flow: it
// reports exactly which books would move and where, without touching disk.
func (s *Server) handleReorganizePreview(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()

	sum, err := s.buildReorganizePlans(ctx)
	if err != nil {
		if c.GetHeader("HX-Request") == "true" {
			c.HTML(http.StatusInternalServerError, "reorganize_preview.html", gin.H{"Error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to evaluate library: " + err.Error()})
		return
	}

	if c.GetHeader("HX-Request") == "true" {
		c.HTML(http.StatusOK, "reorganize_preview.html", gin.H{
			"Moves":     sum.Moves,
			"MoveCount": len(sum.Moves),
			"Unchanged": sum.Unchanged,
			"Missing":   sum.Missing,
			"Total":     sum.Total,
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"moves":     sum.Moves,
		"unchanged": sum.Unchanged,
		"missing":   sum.Missing,
		"total":     sum.Total,
	})
}

// handleReorganizeLibrary applies a reorganize: it re-evaluates the dry-run
// plan and queues only the books whose on-disk paths differ from the current
// naming templates. Books that already match are left untouched.
func (s *Server) handleReorganizeLibrary(c *gin.Context) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	sum, err := s.buildReorganizePlans(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to evaluate library: " + err.Error()})
		return
	}

	queued := 0
	alreadyQueued := 0
	failed := 0
	for i := range sum.Moves {
		m := &sum.Moves[i]
		dl := &database.DownloadQueue{
			BookID: m.BookID,
			ASIN:   m.ASIN,
			Status: database.DownloadStatusReorganize,
		}
		if insertErr := s.db.EnqueueDownload(ctx, dl); insertErr != nil {
			if errors.Is(insertErr, database.ErrDownloadAlreadyQueued) {
				alreadyQueued++
				continue
			}
			failed++
			webLog.Warn().Err(insertErr).Str("asin", m.ASIN).Msg("reorganize: queue insert failed")
			continue
		}
		queued++
	}

	msg := fmt.Sprintf("Queued %d book(s) to move; %d already queued or running, %d already organized, %d missing on disk", queued, alreadyQueued, sum.Unchanged, sum.Missing)
	if failed > 0 {
		msg += fmt.Sprintf(", %d failed to queue", failed)
	}
	if c.GetHeader("HX-Request") == "true" {
		c.HTML(http.StatusOK, "settings_saved.html", gin.H{"Message": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success":        true,
		"message":        msg,
		"queued":         queued,
		"already_queued": alreadyQueued,
		"unchanged":      sum.Unchanged,
		"missing":        sum.Missing,
		"failed":         failed,
	})
}

// describeHearthShelfAddress turns the route a HearthShelf connection actually
// uses into something a person can read.
//
// The stored URL is chosen for REACHABILITY, not for display: on a container
// host it is usually a Docker bridge address like http://172.17.0.13, and on a
// home LAN a private IP. Both are correct - they are the fastest route and they
// keep working when the internet is down - but shown bare they look like a
// misconfiguration, because nothing about "172.17.0.13" says "the Unraid server
// I connected through HearthShelf".
//
// So the card shows the explanation and keeps the raw address as a title
// attribute for anyone debugging.
func describeHearthShelfAddress(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "via HearthShelf"
	}
	host := u.Hostname()
	switch {
	case isDockerBridgeHost(host):
		return "via HearthShelf - direct on this Docker network"
	case isPrivateHostname(host):
		return "via HearthShelf - direct on your local network"
	default:
		return "via HearthShelf"
	}
}

func isDockerBridgeHost(host string) bool {
	o := strings.Split(host, ".")
	if len(o) != 4 {
		return false
	}
	a, err1 := strconv.Atoi(o[0])
	b, err2 := strconv.Atoi(o[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return a == 172 && b >= 17 && b <= 31
}

// isPrivateHostname reports RFC1918 / loopback / link-local / .local hosts.
func isPrivateHostname(host string) bool {
	h := strings.ToLower(host)
	if h == "localhost" || strings.HasSuffix(h, ".local") {
		return true
	}
	o := strings.Split(h, ".")
	if len(o) != 4 {
		return false
	}
	n := make([]int, 4)
	for i, part := range o {
		v, err := strconv.Atoi(part)
		if err != nil || v < 0 || v > 255 {
			return false
		}
		n[i] = v
	}
	switch {
	case n[0] == 10, n[0] == 127:
		return true
	case n[0] == 172 && n[1] >= 16 && n[1] <= 31:
		return true
	case n[0] == 192 && n[1] == 168:
		return true
	case n[0] == 169 && n[1] == 254:
		return true
	}
	return false
}
