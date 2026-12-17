package library

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mstrhakr/audplexus/internal/database"
	audible "github.com/mstrhakr/go-audible"
)

type audibleRoundTripFunc func(*http.Request) (*http.Response, error)

func (f audibleRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAudibleCoordinatorPersistsOnlyReadableSignedRateLimits(t *testing.T) {
	ctx := context.Background()
	db := database.NewStubDB()
	c, err := newAudibleCoordinator(ctx, db, "account-a")
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	transport := &audibleCoordinatedTransport{
		coordinator: c,
		base: audibleRoundTripFunc(func(*http.Request) (*http.Response, error) {
			requests++
			return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"3600"}}, Body: io.NopCloser(strings.NewReader("limited"))}, nil
		}),
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/1.0/library", nil)
	req.Header.Set("x-adp-signature", "test")
	req.Header.Set("Accept", "application/json")
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	restored, err := newAudibleCoordinator(ctx, db, "account-a")
	if err != nil {
		t.Fatal(err)
	}
	if until := restored.state.Until; until.Before(time.Now().Add(59 * time.Minute)) {
		t.Fatalf("restored cooldown %v is too short", until)
	}
	if _, err := transport.RoundTrip(req); !errors.Is(err, audible.ErrRateLimited) {
		t.Fatalf("cooled request error = %v", err)
	}
	other, err := newAudibleCoordinator(ctx, db, "account-b")
	if err != nil || other.wait(ctx) != nil {
		t.Fatalf("other account unexpectedly paused: %v", err)
	}
	unsigned := req.Clone(ctx)
	unsigned.Header = make(http.Header)
	if _, err := transport.RoundTrip(unsigned); err != nil || requests != 2 {
		t.Fatalf("unsigned request: requests=%d error=%v", requests, err)
	}
	cdn := req.Clone(ctx)
	cdn.Header = req.Header.Clone()
	cdn.Header.Set("Accept", "audio/mpeg, audio/x-m4a, audio/aax, */*")
	if _, err := transport.RoundTrip(cdn); err != nil || requests != 3 {
		t.Fatalf("signed CDN request: requests=%d error=%v", requests, err)
	}
	otherHost, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://cdn.example.test/file", nil)
	otherHost.Header = req.Header.Clone()
	if _, err := transport.RoundTrip(otherHost); !errors.Is(err, audible.ErrRateLimited) || requests != 3 {
		t.Fatalf("redirected API request: requests=%d error=%v", requests, err)
	}
	activation := req.Clone(ctx)
	activation.Header = req.Header.Clone()
	activation.Header.Del("Accept")
	if _, err := transport.RoundTrip(activation); err != nil || requests != 4 {
		t.Fatalf("signed activation request: requests=%d error=%v", requests, err)
	}
}

type audibleReadFailure struct{}

func (audibleReadFailure) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (audibleReadFailure) Close() error             { return nil }

func TestAudibleCoordinatorDoesNotClassifyUnreadableResponses(t *testing.T) {
	db := database.NewStubDB()
	c, err := newAudibleCoordinator(context.Background(), db, "account")
	if err != nil {
		t.Fatal(err)
	}
	body := &audibleCoordinatedBody{ReadCloser: audibleReadFailure{}, coordinator: c, status: 429, retryAfter: "3600"}
	if _, err := io.ReadAll(body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read error = %v", err)
	}
	restored, err := newAudibleCoordinator(context.Background(), db, "account")
	if err != nil || !restored.state.Until.IsZero() {
		t.Fatalf("unexpected stored cooldown: %+v, %v", restored, err)
	}
}

func TestAudibleCoordinatorWaitHonorsCancellation(t *testing.T) {
	c, err := newAudibleCoordinator(context.Background(), database.NewStubDB(), "account")
	if err != nil {
		t.Fatal(err)
	}
	c.nextStart = time.Now().Add(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait error = %v", err)
	}
}

func TestAudibleCoordinatorPacesAccountRequests(t *testing.T) {
	c, err := newAudibleCoordinator(context.Background(), database.NewStubDB(), "account")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := c.wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second request was not paced: %v", err)
	}
}

type audibleFailingSettingsDB struct {
	*database.StubDB
}

type audibleBlockingSettingsDB struct {
	*database.StubDB
	started chan struct{}
	release chan struct{}
}

func (db *audibleBlockingSettingsDB) SetSetting(ctx context.Context, key, value string) error {
	close(db.started)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-db.release:
		return db.StubDB.SetSetting(ctx, key, value)
	}
}

func TestAudibleCoordinatorWaitCancelsDuringPersistence(t *testing.T) {
	db := &audibleBlockingSettingsDB{
		StubDB:  database.NewStubDB(),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	c, err := newAudibleCoordinator(context.Background(), db, "account")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.recordRateLimit(context.Background(), "60") }()
	<-db.started

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	waitDone := make(chan error, 1)
	go func() { waitDone <- c.wait(ctx) }()
	select {
	case err = <-waitDone:
	case <-time.After(time.Second):
		close(db.release)
		<-done
		t.Fatal("wait did not honor cancellation while persistence was blocked")
	}
	close(db.release)
	if writeErr := <-done; writeErr != nil {
		t.Fatal(writeErr)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait during persistence = %v", err)
	}
}

func (db *audibleFailingSettingsDB) SetSetting(context.Context, string, string) error {
	return errors.New("settings write failed")
}

func TestAudibleCoordinatorFailsClosedOnPersistenceError(t *testing.T) {
	db := &audibleFailingSettingsDB{StubDB: database.NewStubDB()}
	c, err := newAudibleCoordinator(context.Background(), db, "account")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.recordRateLimit(context.Background(), "60"); err == nil {
		t.Fatal("expected persistence error")
	}
	if err := c.wait(context.Background()); err == nil || !strings.Contains(err.Error(), "settings write failed") {
		t.Fatalf("subsequent request must fail closed: %v", err)
	}
}

func TestAudibleCoordinatorNeverShortensActiveCooldown(t *testing.T) {
	c, err := newAudibleCoordinator(context.Background(), database.NewStubDB(), "account")
	if err != nil {
		t.Fatal(err)
	}

	if err := c.recordRateLimit(context.Background(), "3600"); err != nil {
		t.Fatal(err)
	}
	first := c.state.Until
	if err := c.recordRateLimit(context.Background(), "10"); err != nil {
		t.Fatal(err)
	}
	if !c.state.Until.Equal(first) {
		t.Fatalf("later response shortened cooldown from %v to %v", first, c.state.Until)
	}
}

func TestAudibleCoordinatorResetsBackoffAfterSuccessfulRequest(t *testing.T) {
	db := database.NewStubDB()
	c, err := newAudibleCoordinator(context.Background(), db, "account")
	if err != nil {
		t.Fatal(err)
	}
	c.state = audibleCooldownState{Until: time.Now().Add(-time.Minute), Failures: 4}
	if err := c.recordSuccess(context.Background()); err != nil {
		t.Fatal(err)
	}
	restored, err := newAudibleCoordinator(context.Background(), db, "account")
	if err != nil || restored.state.Failures != 0 || !restored.state.Until.IsZero() {
		t.Fatalf("restored state after success = %+v, %v", restored.state, err)
	}
}
