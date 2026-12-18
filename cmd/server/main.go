package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/mstrhakr/audplexus/internal/audio"
	"github.com/mstrhakr/audplexus/internal/audnexus"
	"github.com/mstrhakr/audplexus/internal/auth"
	"github.com/mstrhakr/audplexus/internal/config"
	appcrypto "github.com/mstrhakr/audplexus/internal/crypto"
	"github.com/mstrhakr/audplexus/internal/database"
	"github.com/mstrhakr/audplexus/internal/library"
	"github.com/mstrhakr/audplexus/internal/logging"
	"github.com/mstrhakr/audplexus/internal/mediaserver"
	"github.com/mstrhakr/audplexus/internal/organizer"
	"github.com/mstrhakr/audplexus/internal/scheduler"
	"github.com/mstrhakr/audplexus/internal/web"
	audible "github.com/mstrhakr/go-audible"
)

var log = logging.Component("main")

func main() {
	// Load configuration
	configPath := filepath.Join(getConfigDir(), "config.yaml")
	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: failed to load config: %v\n", err)
		os.Exit(1)
	}
	cfg.LoadFromEnv()

	// Initialize logging (must happen after config is loaded)
	logging.Init(cfg.Log.Level, cfg.Log.JSON, logging.FileConfig{
		Enabled:    cfg.Log.FileEnabled,
		Path:       cfg.Log.FilePath,
		MaxSizeMB:  cfg.Log.FileMaxSizeMB,
		MaxBackups: cfg.Log.FileMaxBackups,
		MaxAgeDays: cfg.Log.FileMaxAgeDays,
		Compress:   cfg.Log.FileCompress,
	})
	log = logging.Component("main")

	log.Info().
		Int("port", cfg.Server.Port).
		Str("db_type", cfg.Database.Type).
		Str("output_format", cfg.Output.Format).
		Str("log_level", cfg.Log.Level).
		Msg("starting audplexus")

	// Initialize database
	db, err := initDatabase(cfg)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to initialize database")
	}
	defer db.Close()
	log.Debug().Str("type", cfg.Database.Type).Msg("database connection established")

	if err := db.Migrate(); err != nil {
		log.Fatal().Err(err).Msg("failed to run migrations")
	}
	log.Info().Msg("database migrations complete")

	// Auth bootstrap: seed the API key (idempotent), pick a sane default
	// auth_method for the install kind, and launch the session GC.
	if _, err := auth.SeedAPIKey(context.Background(), db); err != nil {
		log.Warn().Err(err).Msg("seed api key failed")
	}
	seedAuthDefaults(context.Background(), db)

	// One-shot startup pass: decode HTML entities (e.g. "&amp;", "&uacute;")
	// that older sync runs left in book text fields. Idempotent — books that
	// are already clean are skipped without writes.
	if fixed, err := library.CleanupTextFields(context.Background(), db); err != nil {
		log.Warn().Err(err).Msg("title cleanup pass failed")
	} else if fixed > 0 {
		log.Info().Int("books_updated", fixed).Msg("title cleanup: decoded HTML entities in existing book rows")
	}

	// Apply runtime-configurable settings stored in DB (override config file defaults).
	applyDBSettings(db, cfg)

	// Re-apply logger configuration after DB settings are merged.
	logging.Init(cfg.Log.Level, cfg.Log.JSON, logging.FileConfig{
		Enabled:    cfg.Log.FileEnabled,
		Path:       cfg.Log.FilePath,
		MaxSizeMB:  cfg.Log.FileMaxSizeMB,
		MaxBackups: cfg.Log.FileMaxBackups,
		MaxAgeDays: cfg.Log.FileMaxAgeDays,
		Compress:   cfg.Log.FileCompress,
	})
	log = logging.Component("main")

	// Ensure directories exist
	for _, dir := range []string{cfg.Paths.Audiobooks, cfg.Paths.Downloads, cfg.Paths.Config} {
		if err := os.MkdirAll(dir, 0750); err != nil {
			log.Fatal().Err(err).Str("path", dir).Msg("failed to create directory")
		}
		log.Debug().Str("path", dir).Msg("directory ready")
	}

	// Initialize Audible client - first try to get marketplace from existing credentials
	credPath := filepath.Join(cfg.Paths.Config, "credentials.json")
	marketplace, region := detectMarketplace(credPath)
	audibleClient := audible.NewClient(marketplace)
	if err := loadCredentials(audibleClient, credPath); err != nil {
		log.Warn().Err(err).Msg("no audible credentials loaded — authenticate via the web UI")
	} else {
		// Marketplace/region are detected from credentials before client init.
		log.Info().Msg("audible credentials loaded")
	}

	// Initialize FFmpeg (auto-downloads if not on system PATH)
	ffmpeg, err := audio.NewFFmpeg(cfg.Paths.Config)
	if err != nil {
		log.Warn().Err(err).Msg("ffmpeg not available — audio processing will fail")
	} else {
		log.Info().Msg("ffmpeg initialized")
	}

	// Initialize services
	syncSvc := library.NewSyncService(db, audibleClient, cfg.Paths.Audiobooks)
	anClient := audnexus.NewClientWithRegion(region)
	log.Info().Str("region", region).Msg("audnexus client initialized with region")
	// Wire optional dependencies for the Metadata Repair sync phase.
	// Both are tolerated as nil at the SyncService boundary so tests
	// and lightweight uses don't have to construct them.
	syncSvc.SetFFmpeg(ffmpeg)
	syncSvc.SetAudnexusClient(anClient)
	org := organizer.NewPlexOrganizer(db, ffmpeg, cfg.Paths.Audiobooks, cfg.Output.EmbedCover, cfg.Output.ChapterFile, cfg.Output.PlexMatchFile)

	// First-boot synthesis: if library_destinations is empty AND legacy
	// single-backend settings are present (MEDIA_SERVER + per-type config),
	// create one library_destinations row from them. No-op once destinations
	// exist. After this, the per-download fan-out reads from
	// library_destinations directly.
	if err := library.SynthesizeLibraryDestinationsIfEmpty(context.Background(), db); err != nil {
		log.Warn().Err(err).Msg("first-boot library_destinations synthesis failed; continuing")
	}

	// Per-install encryption key for credentials at rest. Generated on first
	// boot; losing it means re-authenticating each account (tokens become
	// undecryptable), so it lives next to the DB in the config dir.
	encKey, err := appcrypto.LoadOrCreateKey(filepath.Join(cfg.Paths.Config, "audplexus.key"))
	if err != nil {
		log.Fatal().Err(err).Msg("failed to load/create encryption key")
	}
	credBox, err := appcrypto.NewBox(encKey)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to initialize credential encryption")
	}

	// First-boot synthesis for multiple Audible accounts: if audible_accounts
	// is empty AND a legacy credentials.json exists, create one account row
	// from it (encrypted) so single-account installs upgrade seamlessly.
	// No-op once any account exists.
	if err := library.SynthesizeAudibleAccountIfEmpty(context.Background(), db, credPath, credBox); err != nil {
		log.Warn().Err(err).Msg("first-boot audible account synthesis failed; continuing")
	}

	// AccountManager owns one Audible client per connected account and is the
	// source of truth for download/sync routing. Built after synthesis so it
	// picks up the migrated account.
	accountMgr := library.NewAccountManager(context.Background(), db, credBox)
	syncSvc.SetAccountManager(accountMgr)

	// Legacy single-backend selection — still used by Settings UI rendering,
	// reconcile, and diagnostics until those paths read from
	// library_destinations directly. The DOWNLOAD pipeline, however, fans
	// out via DestinationManager (multi-destination) below.
	mediaServerType := mediaserver.Resolve(context.Background(), db)
	mediaSvr, err := mediaserver.New(mediaServerType, db, anClient, cfg.Paths.Audiobooks)
	if err != nil {
		log.Fatal().Err(err).Str("type", string(mediaServerType)).Msg("failed to construct media server backend")
	}
	log.Info().Str("backend", string(mediaServerType)).Msg("legacy single-backend resolved (fallback only — fan-out via DestinationManager when destinations are configured)")

	// Multi-destination fan-out for per-book post-organize work. Reads from
	// library_destinations, runs each destination concurrently (bounded),
	// records per-destination outcomes in book_library_destinations.
	// The credential box lets the manager renew a HearthShelf-issued key before
	// a push, so a one-click destination keeps working without the user
	// reconnecting by hand when its credential lapses.
	destinations := library.NewDestinationManager(db, anClient, cfg.Paths.Audiobooks, 0).
		WithCredentialBox(credBox)

	dlMgr := library.NewDownloadManager(
		db,
		audibleClient,
		ffmpeg,
		anClient,
		org,
		cfg.Paths.Audiobooks,
		cfg.Paths.Downloads,
		cfg.Output.Format,
		cfg.Output.EmbedCover,
		cfg.Download.DownloadConcurrency,
		cfg.Download.DecryptConcurrency,
		cfg.Download.ProcessConcurrency,
		mediaSvr,
		destinations,
	)
	dlMgr.SetAccountManager(accountMgr)

	// Start download manager
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dlMgr.Start(ctx)
	defer dlMgr.Stop()
	log.Info().Msg("download manager started")

	// Session garbage collector — reaps expired session rows hourly.
	// Already-expired sessions fail ResolveSession the moment they pass
	// their deadline, so this is purely housekeeping.
	auth.StartGC(ctx, db, 0)

	// Start scheduler
	sched := scheduler.New(syncSvc, dlMgr)
	if cfg.Sync.Mode != "" {
		sched.SetSyncMode(cfg.Sync.Mode)
	}
	sched.SetAutoQueueMode(library.AutoQueueMode(cfg.Sync.AutoQueueMode))
	if cfg.Sync.Enabled && cfg.Sync.Schedule != "" {
		if err := sched.SetSyncSchedule(cfg.Sync.Schedule); err != nil {
			log.Error().Err(err).Str("schedule", cfg.Sync.Schedule).Msg("invalid sync schedule")
		}
	}
	sched.Start()
	defer sched.Stop()
	log.Info().Bool("enabled", cfg.Sync.Enabled).Str("schedule", cfg.Sync.Schedule).Msg("scheduler started")

	// Start web server
	webServer := web.NewServer(db, syncSvc, dlMgr, sched, anClient, org, audibleClient, accountMgr, ffmpeg, credPath, credBox, cfg.Server.Port, cfg.Paths.Audiobooks, cfg.Paths.Downloads, cfg.Paths.Config)

	// Login throttle GC — drops expired (ip, username) buckets so the map
	// doesn't grow unbounded during a username-enumeration attack. Sweeps
	// every 5 minutes; entries naturally expire after the throttle window.
	webServer.AuthManager().Throttle.StartGC(ctx, 0)
	go func() {
		if err := webServer.Start(); err != nil {
			log.Fatal().Err(err).Msg("web server failed")
		}
	}()
	log.Info().Int("port", cfg.Server.Port).Msg("web server started")

	// Wait for shutdown signal
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	sig := <-quit
	log.Info().Str("signal", sig.String()).Msg("shutting down")
}

func initDatabase(cfg *config.Config) (database.Database, error) {
	switch cfg.Database.Type {
	case "sqlite":
		dbPath := cfg.Database.Path
		if dbPath == "" {
			dbPath = filepath.Join(cfg.Paths.Config, "audible.db")
		}
		if err := os.MkdirAll(filepath.Dir(dbPath), 0750); err != nil {
			return nil, fmt.Errorf("create db directory: %w", err)
		}
		return database.NewSQLite(dbPath)
	case "postgres":
		if cfg.Database.DSN == "" {
			return nil, fmt.Errorf("postgres DSN is required")
		}
		return database.NewPostgres(cfg.Database.DSN)
	default:
		return nil, fmt.Errorf("unsupported database type: %s", cfg.Database.Type)
	}
}

func loadCredentials(client *audible.Client, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var creds audible.Credentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return fmt.Errorf("parse credentials: %w", err)
	}
	client.SetCredentials(&creds)
	return nil
}

// seedAuthDefaults picks an initial auth_method for the installation.
//
//   - Fresh install (no books, no destinations, no settings → no auth_method
//     yet and no "onboarded" marker): default to none + disabled_for_localhost
//     so the app boots without a baked-in admin login.
//
//   - If both AUDPLEXUS_ADMIN_USERNAME and AUDPLEXUS_ADMIN_PASSWORD are set,
//     we treat that as an explicit bootstrap override and enable Forms auth for
//     the first-user setup. This is the only built-in default path, and it is
//     intentionally opt-in via environment.
//
//   - Upgrade install (has data but no auth_method): default to none with
//     auth_required=disabled_for_localhost so loopback integrations keep
//     working without surprises. A nag banner appears on every page until
//     the operator switches it on under Settings → Security.
//
// Already-configured installs (auth_method already set) are left alone.
func seedAuthDefaults(ctx context.Context, db database.Database) {
	existing, _ := db.GetSetting(ctx, auth.SettingKeyAuthMethod)
	if existing != "" {
		return
	}

	username := strings.TrimSpace(os.Getenv("AUDPLEXUS_ADMIN_USERNAME"))
	password := strings.TrimSpace(os.Getenv("AUDPLEXUS_ADMIN_PASSWORD"))
	if username != "" && password != "" {
		count, err := db.CountUsers(ctx)
		if err == nil && count == 0 {
			if _, err := auth.CreateOrUpdateAdmin(ctx, db, username, password); err != nil {
				log.Warn().Err(err).Str("username", username).Msg("failed to bootstrap admin from env")
			} else {
				_ = db.SetSetting(ctx, auth.SettingKeyAuthMethod, string(auth.AuthMethodForms))
				_ = db.SetSetting(ctx, auth.SettingKeyAuthRequired, string(auth.AuthRequiredEnabled))
				log.Info().Str("username", username).Msg("auth defaults seeded: forms + required from env bootstrap")
				return
			}
		}
	}

	// "Has any prior state" heuristic. onboarded is set by the setup wizard
	// completion handler — its presence is the most reliable upgrade
	// indicator since brand-new DBs always start with it empty.
	onboarded, _ := db.GetSetting(ctx, "onboarded")
	isFresh := onboarded == ""
	if isFresh {
		_ = db.SetSetting(ctx, auth.SettingKeyAuthMethod, string(auth.AuthMethodNone))
		_ = db.SetSetting(ctx, auth.SettingKeyAuthRequired, string(auth.AuthRequiredDisabledForLocalhost))
		log.Info().Msg("auth defaults seeded: NONE (fresh install) — opt in with AUDPLEXUS_ADMIN_USERNAME / AUDPLEXUS_ADMIN_PASSWORD")
		return
	}
	_ = db.SetSetting(ctx, auth.SettingKeyAuthMethod, string(auth.AuthMethodNone))
	_ = db.SetSetting(ctx, auth.SettingKeyAuthRequired, string(auth.AuthRequiredDisabledForLocalhost))
	log.Warn().Msg("auth defaults seeded: NONE (upgrade install) — enable via Settings → Security")
}

func getConfigDir() string {
	if v := os.Getenv("CONFIG_PATH"); v != "" {
		return v
	}
	return "/config"
}

// applyDBSettings reads runtime-configurable values that the user may have
// changed via the web UI and applies them so they survive restarts.
func applyDBSettings(db database.Database, cfg *config.Config) {
	ctx := context.Background()

	// Config file/env provide defaults; persisted DB settings are user-facing
	// runtime preferences that override defaults when present.
	cfg.Output.Format = resolveStringSetting(ctx, db, "output_format", cfg.Output.Format)
	cfg.Output.EmbedCover = resolveBoolSetting(ctx, db, "embed_cover", cfg.Output.EmbedCover)
	cfg.Output.ChapterFile = resolveBoolSetting(ctx, db, "chapter_file", cfg.Output.ChapterFile)
	cfg.Output.PlexMatchFile = resolveBoolSetting(ctx, db, "plexmatch_file", cfg.Output.PlexMatchFile)

	cfg.Sync.Schedule = resolveStringSetting(ctx, db, "sync_schedule", cfg.Sync.Schedule)
	cfg.Sync.Enabled = resolveBoolSetting(ctx, db, "sync_enabled", cfg.Sync.Enabled)
	cfg.Sync.Mode = resolveStringSetting(ctx, db, "sync_mode", cfg.Sync.Mode)
	fallbackAutoQueueMode := library.AutoQueueOff
	if cfg.Sync.AutoQueueMode != "" {
		if mode, ok := library.ParseAutoQueueMode(cfg.Sync.AutoQueueMode); ok {
			fallbackAutoQueueMode = mode
		} else {
			log.Error().Str("mode", cfg.Sync.AutoQueueMode).Msg("invalid configured auto-queue mode; falling back to legacy setting")
			if cfg.Sync.AutoQueueNew {
				fallbackAutoQueueMode = library.AutoQueueMissing
			}
		}
	} else if cfg.Sync.AutoQueueNew {
		fallbackAutoQueueMode = library.AutoQueueMissing
	}
	if mode, err := library.ResolveAutoQueueMode(ctx, db, fallbackAutoQueueMode); err != nil {
		log.Error().Err(err).Msg("failed to resolve auto-queue mode")
		cfg.Sync.AutoQueueMode = string(fallbackAutoQueueMode)
	} else {
		cfg.Sync.AutoQueueMode = string(mode)
	}
	cfg.Sync.AutoQueueNew = cfg.Sync.AutoQueueMode == string(library.AutoQueueMissing)

	cfg.Download.DownloadConcurrency = resolveIntSetting(ctx, db, "download_concurrency", cfg.Download.DownloadConcurrency)
	cfg.Download.DecryptConcurrency = resolveIntSetting(ctx, db, "decrypt_concurrency", cfg.Download.DecryptConcurrency)
	cfg.Download.ProcessConcurrency = resolveIntSetting(ctx, db, "process_concurrency", cfg.Download.ProcessConcurrency)

	cfg.Log.Level = resolveStringSetting(ctx, db, "log_level", cfg.Log.Level)
	cfg.Log.FileEnabled = resolveBoolSetting(ctx, db, "log_file_enabled", cfg.Log.FileEnabled)
	cfg.Log.FilePath = resolveStringSetting(ctx, db, "log_file_path", cfg.Log.FilePath)
	cfg.Log.FileMaxSizeMB = resolveIntSetting(ctx, db, "log_file_max_size_mb", cfg.Log.FileMaxSizeMB)
	cfg.Log.FileMaxBackups = resolveIntSetting(ctx, db, "log_file_max_backups", cfg.Log.FileMaxBackups)
	cfg.Log.FileMaxAgeDays = resolveIntSetting(ctx, db, "log_file_max_age_days", cfg.Log.FileMaxAgeDays)
	cfg.Log.FileCompress = resolveBoolSetting(ctx, db, "log_file_compress", cfg.Log.FileCompress)

	// Seed Plex values from config/env once if DB has not been configured yet.
	_ = resolveStringSetting(ctx, db, "plex_url", cfg.Plex.URL)
	_ = resolveStringSetting(ctx, db, "plex_token", cfg.Plex.Token)

	// Seed Emby values from env (no config-file equivalent yet — env-only path
	// is the simplest way to bootstrap a new install).
	_ = resolveStringSetting(ctx, db, mediaserver.SettingKeyType, os.Getenv("MEDIA_SERVER"))
	_ = resolveStringSetting(ctx, db, "emby_url", os.Getenv("EMBY_URL"))
	_ = resolveStringSetting(ctx, db, "emby_api_key", os.Getenv("EMBY_API_KEY"))
	_ = resolveStringSetting(ctx, db, "emby_library_id", os.Getenv("EMBY_LIBRARY_ID"))
	_ = resolveStringSetting(ctx, db, "emby_library_path", os.Getenv("EMBY_LIBRARY_PATH"))
}

func resolveStringSetting(ctx context.Context, db database.Database, key, fallback string) string {
	v, _ := db.GetSetting(ctx, key)
	v = trim(v)
	if v != "" {
		return v
	}
	fallback = trim(fallback)
	if fallback != "" {
		_ = db.SetSetting(ctx, key, fallback)
	}
	return fallback
}

func resolveBoolSetting(ctx context.Context, db database.Database, key string, fallback bool) bool {
	v, _ := db.GetSetting(ctx, key)
	v = trim(v)
	if v == "" {
		_ = db.SetSetting(ctx, key, strconv.FormatBool(fallback))
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return b
}

func resolveIntSetting(ctx context.Context, db database.Database, key string, fallback int) int {
	v, _ := db.GetSetting(ctx, key)
	v = trim(v)
	if v == "" {
		_ = db.SetSetting(ctx, key, strconv.Itoa(fallback))
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func trim(s string) string {
	return strings.TrimSpace(s)
}

// detectMarketplace reads credentials file to get marketplace before client initialization.
// Returns US marketplace as default if credentials cannot be read.
func detectMarketplace(credPath string) (audible.Marketplace, string) {
	data, err := os.ReadFile(credPath)
	if err != nil {
		return audible.MarketplaceUS, "us"
	}

	var creds struct {
		Marketplace string `json:"marketplace"`
	}
	if err := json.Unmarshal(data, &creds); err != nil {
		return audible.MarketplaceUS, "us"
	}

	if creds.Marketplace != "" {
		if mp, ok := audible.GetMarketplace(creds.Marketplace); ok {
			return mp, mp.CountryCode
		}
	}

	return audible.MarketplaceUS, "us"
}
