package mediaserver

import (
	"context"
	"testing"
	"time"

	"github.com/mstrhakr/audplexus/internal/database"
)

// TestBackendsImplementInterface is a compile-time assertion that all
// concrete backend types satisfy Backend. Guards against forgetting to
// implement OnBookOrganized on a new backend.
func TestBackendsImplementInterface(t *testing.T) {
	var _ Backend = (*PlexBackend)(nil)
	var _ Backend = (*EmbyBackend)(nil)
}

// TestNotConfiguredBackendReturnsTypedOutcome confirms the contract: a
// not-configured backend must return SkippedNotConfigured rather than
// silently no-op'ing. This is the central rule of the new operational
// contract — backends never lie to the caller about doing nothing.
func TestNotConfiguredBackendReturnsTypedOutcome(t *testing.T) {
	t.Setenv("PLEX_URL", "")
	t.Setenv("PLEX_TOKEN", "")
	t.Setenv("PLEX_SECTION_ID", "")
	t.Setenv("EMBY_URL", "")
	t.Setenv("EMBY_API_KEY", "")
	t.Setenv("EMBY_LIBRARY_ID", "")

	db := newSettingsOnlyStubDB()

	for _, tc := range []struct {
		name    string
		backend Backend
	}{
		{"plex", NewPlex(db, "/audiobooks")},
		{"emby", NewEmby(db, nil, "/audiobooks")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcomes := tc.backend.OnBookOrganized(context.Background(), OrganizedBook{
				BookID:    1,
				ASIN:      "B0TEST",
				Title:     "Test Book",
				LocalPath: "/audiobooks/Author/Test Book.m4b",
			})
			if len(outcomes) == 0 {
				t.Fatal("not-configured backend returned no outcomes; contract requires at least one SkippedNotConfigured outcome")
			}
			for _, o := range outcomes {
				if o.Status != OutcomeSkippedNotConfigured {
					t.Errorf("op=%s status=%q, want %q (not-configured backend must announce skip, not silently no-op)",
						o.Operation, o.Status, OutcomeSkippedNotConfigured)
				}
			}
		})
	}
}

// settingsOnlyStubDB satisfies database.Database with returning zero values
// from every method except GetSetting/SetSetting which act as a real
// in-memory map. Backend tests only exercise settings; everything else
// would represent unintended coupling and is left to fail at runtime.
type settingsOnlyStubDB struct {
	settings map[string]string
}

func newSettingsOnlyStubDB() *settingsOnlyStubDB {
	return &settingsOnlyStubDB{settings: map[string]string{}}
}

// Settings — the only methods backends call in this test path.
func (s *settingsOnlyStubDB) GetSetting(ctx context.Context, key string) (string, error) {
	return s.settings[key], nil
}
func (s *settingsOnlyStubDB) SetSetting(ctx context.Context, key, value string) error {
	s.settings[key] = value
	return nil
}

// Everything else: minimal zero-value stubs to satisfy the interface.
func (s *settingsOnlyStubDB) Close() error                                  { return nil }
func (s *settingsOnlyStubDB) Migrate() error                                { return nil }
func (s *settingsOnlyStubDB) Reset(ctx context.Context) error               { return nil }
func (s *settingsOnlyStubDB) GetBook(ctx context.Context, id int64) (*database.Book, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) GetBookByASIN(ctx context.Context, asin string) (*database.Book, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) ListBooks(ctx context.Context, f database.BookFilter) ([]database.Book, int, error) {
	return nil, 0, nil
}
func (s *settingsOnlyStubDB) CountBooksByStatus(ctx context.Context) (map[database.BookStatus]int, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) UpsertBook(ctx context.Context, b *database.Book) error { return nil }
func (s *settingsOnlyStubDB) UpsertBookFromSync(ctx context.Context, b *database.Book, status *database.BookStatus) error { return nil }
func (s *settingsOnlyStubDB) ReconcileBookFile(ctx context.Context, b *database.Book, status database.BookStatus, path string, size int64) (bool, error) { return false, nil }
func (s *settingsOnlyStubDB) UpdateBookStatus(ctx context.Context, id int64, status database.BookStatus) error {
	return nil
}
func (s *settingsOnlyStubDB) DeleteBook(ctx context.Context, id int64) error { return nil }
func (s *settingsOnlyStubDB) EnqueueDownload(ctx context.Context, i *database.DownloadQueue) error {
	return nil
}
func (s *settingsOnlyStubDB) EnqueueAutomaticDownload(ctx context.Context, i *database.DownloadQueue) (bool, error) { return false, nil }
func (s *settingsOnlyStubDB) PrepareDownloadExclusion(ctx context.Context, ids []int64, token string, expires time.Time) (*database.ExclusionPreview, error) { return nil, nil }
func (s *settingsOnlyStubDB) FinishDownloadExclusion(ctx context.Context, token string, apply, remove bool) (int, error) { return 0, nil }
func (s *settingsOnlyStubDB) RestoreAutomaticDownloads(ctx context.Context, ids []int64) ([]int64, error) { return nil, nil }
func (s *settingsOnlyStubDB) GetNextPendingDownload(ctx context.Context) (*database.DownloadQueue, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) GetNextPendingDownloadForAccounts(ctx context.Context, filter database.DownloadAccountFilter) (*database.DownloadQueue, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) RequeueRateLimitedDownload(ctx context.Context, item *database.DownloadQueue, reason string) error {
	return nil
}
func (s *settingsOnlyStubDB) UpdateDownload(ctx context.Context, i *database.DownloadQueue) error {
	return nil
}
func (s *settingsOnlyStubDB) ListDownloads(ctx context.Context, status *database.DownloadStatus) ([]database.DownloadQueue, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) CancelDownload(ctx context.Context, id int64) error  { return nil }
func (s *settingsOnlyStubDB) RetryDownload(ctx context.Context, id int64) error   { return nil }
func (s *settingsOnlyStubDB) RetryAllDownloads(ctx context.Context) (int64, error) { return 0, nil }
func (s *settingsOnlyStubDB) CreateSync(ctx context.Context, sync *database.SyncHistory) error {
	return nil
}
func (s *settingsOnlyStubDB) UpdateSync(ctx context.Context, sync *database.SyncHistory) error {
	return nil
}
func (s *settingsOnlyStubDB) GetLastSync(ctx context.Context) (*database.SyncHistory, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) GetActiveDevice(ctx context.Context) (*database.Device, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) SaveDevice(ctx context.Context, d *database.Device) error { return nil }
func (s *settingsOnlyStubDB) ListDevices(ctx context.Context) ([]database.Device, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) DeleteDevice(ctx context.Context, id int64) error { return nil }
func (s *settingsOnlyStubDB) CreateAudibleAccount(ctx context.Context, a *database.AudibleAccount) error {
	return nil
}
func (s *settingsOnlyStubDB) GetAudibleAccount(ctx context.Context, id string) (*database.AudibleAccount, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) GetAudibleAccountByCustomerID(ctx context.Context, customerID string) (*database.AudibleAccount, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) ListAudibleAccounts(ctx context.Context) ([]database.AudibleAccount, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) ListEnabledAudibleAccounts(ctx context.Context) ([]database.AudibleAccount, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) UpdateAudibleAccount(ctx context.Context, a *database.AudibleAccount) error {
	return nil
}
func (s *settingsOnlyStubDB) DeleteAudibleAccount(ctx context.Context, id string) error { return nil }
func (s *settingsOnlyStubDB) SetBookAccount(ctx context.Context, asin, accountID string) error {
	return nil
}
func (s *settingsOnlyStubDB) GetBookAccount(ctx context.Context, asin string) (string, error) {
	return "", nil
}
func (s *settingsOnlyStubDB) ReplaceBookAccounts(ctx context.Context, asin string, accountIDs []string) error {
	return nil
}
func (s *settingsOnlyStubDB) GetBookAccountsForASINs(ctx context.Context, asins []string) (map[string][]string, error) {
	return map[string][]string{}, nil
}
func (s *settingsOnlyStubDB) ListASINsForAccount(ctx context.Context, accountID string) ([]string, error) {
	return nil, nil
}

// Library destinations + book destinations (PR-B). Stub returns zero values.
func (s *settingsOnlyStubDB) CreateLibraryDestination(ctx context.Context, d *database.LibraryDestination) error {
	return nil
}
func (s *settingsOnlyStubDB) GetLibraryDestination(ctx context.Context, id string) (*database.LibraryDestination, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) ListLibraryDestinations(ctx context.Context) ([]database.LibraryDestination, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) ListEnabledLibraryDestinations(ctx context.Context) ([]database.LibraryDestination, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) UpdateLibraryDestination(ctx context.Context, d *database.LibraryDestination) error {
	return nil
}
func (s *settingsOnlyStubDB) DeleteLibraryDestination(ctx context.Context, id string) error {
	return nil
}
func (s *settingsOnlyStubDB) UpsertBookDestination(ctx context.Context, bd *database.BookDestination) error {
	return nil
}
func (s *settingsOnlyStubDB) GetBookDestinations(ctx context.Context, bookID int64) ([]database.BookDestination, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) GetBookDestination(ctx context.Context, bookID int64, destID string) (*database.BookDestination, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) ListBookDestinationsBy(ctx context.Context, destID string, state *database.BookDestinationSyncState) ([]database.BookDestination, error) {
	return nil, nil
}

// Auth methods — backends never touch them; empty defaults satisfy the interface.
func (s *settingsOnlyStubDB) GetUserByUsername(ctx context.Context, u string) (*database.User, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) GetUserByID(ctx context.Context, id int64) (*database.User, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) GetFirstUser(ctx context.Context) (*database.User, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) GetUserByOIDC(ctx context.Context, issuer, subject string) (*database.User, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) CountUsers(ctx context.Context) (int, error)            { return 0, nil }
func (s *settingsOnlyStubDB) UpsertUser(ctx context.Context, u *database.User) error { return nil }
func (s *settingsOnlyStubDB) RotateUserIdentifier(ctx context.Context, id int64, ident string) error {
	return nil
}
func (s *settingsOnlyStubDB) DeleteUser(ctx context.Context, id int64) error { return nil }
func (s *settingsOnlyStubDB) CreateSession(ctx context.Context, sess *database.Session) error {
	return nil
}
func (s *settingsOnlyStubDB) GetSession(ctx context.Context, token string) (*database.Session, error) {
	return nil, nil
}
func (s *settingsOnlyStubDB) TouchSession(ctx context.Context, token string, t time.Time) error {
	return nil
}
func (s *settingsOnlyStubDB) DeleteSession(ctx context.Context, token string) error { return nil }
func (s *settingsOnlyStubDB) DeleteSessionsForUser(ctx context.Context, userID int64) error {
	return nil
}
func (s *settingsOnlyStubDB) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	return 0, nil
}
