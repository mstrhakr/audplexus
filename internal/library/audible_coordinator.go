package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/mstrhakr/audplexus/internal/database"
	audible "github.com/mstrhakr/go-audible"
)

const audibleRequestSpacing = time.Second

type audibleCooldownState struct {
	Until    time.Time `json:"until"`
	Failures int       `json:"failures"`
}

type audibleCooldownError struct {
	until time.Time
}

type audibleCooldownStorageError struct {
	err error
}

func (e *audibleCooldownStorageError) Error() string {
	return fmt.Sprintf("Audible cooldown storage unavailable: %v", e.err)
}

func (e *audibleCooldownStorageError) Unwrap() error { return e.err }

func (e *audibleCooldownError) Error() string {
	return fmt.Sprintf("Audible rate limit: account paused until %s", e.until.Format(time.RFC3339))
}

func (e *audibleCooldownError) Unwrap() error { return audible.ErrRateLimited }

// audibleCoordinator is shared by all clients for one account, including
// clients replaced by AccountManager.Reload.
type audibleCoordinator struct {
	db         database.Database
	key        string
	mu         sync.Mutex
	state      audibleCooldownState
	nextStart  time.Time
	storageErr error
	pending    chan struct{}
	persist    chan struct{}
}

func makeAudibleCoordinator(db database.Database, accountID string) *audibleCoordinator {
	c := &audibleCoordinator{db: db, key: "audible_cooldown_" + accountID, persist: make(chan struct{}, 1)}
	c.persist <- struct{}{}
	return c
}

func newAudibleCoordinator(ctx context.Context, db database.Database, accountID string) (*audibleCoordinator, error) {
	c := makeAudibleCoordinator(db, accountID)
	raw, err := db.GetSetting(ctx, c.key)
	if err != nil {
		return nil, fmt.Errorf("load Audible cooldown: %w", err)
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.state); err != nil {
			return nil, fmt.Errorf("decode Audible cooldown: %w", err)
		}
		if c.state.Failures < 0 {
			return nil, errors.New("invalid Audible cooldown failure count")
		}
	}
	return c, nil
}

func (c *audibleCoordinator) wait(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.mu.Lock()
		if c.storageErr != nil {
			err := c.storageErr
			c.mu.Unlock()
			return &audibleCooldownStorageError{err: err}
		}
		if c.pending != nil {
			pending := c.pending
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-pending:
				continue
			}
		}
		now := time.Now()
		if c.state.Until.After(now) {
			until := c.state.Until
			c.mu.Unlock()
			return &audibleCooldownError{until: until}
		}
		delay := time.Until(c.nextStart)
		if delay <= 0 {
			c.nextStart = now.Add(audibleRequestSpacing)
			c.mu.Unlock()
			return nil
		}
		c.mu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *audibleCoordinator) recordRateLimit(ctx context.Context, retryAfter string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.persist:
	}
	defer func() { c.persist <- struct{}{} }()
	c.mu.Lock()
	if c.storageErr != nil {
		err := c.storageErr
		c.mu.Unlock()
		return &audibleCooldownStorageError{err: err}
	}
	failures := c.state.Failures + 1
	if failures < 1 {
		failures = c.state.Failures
	}
	until, err := audibleCooldownDeadline(time.Now(), retryAfter, failures, audibleCooldownJitter)
	if err != nil {
		c.storageErr = err
		c.mu.Unlock()
		return &audibleCooldownStorageError{err: err}
	}
	if until.Before(c.state.Until) {
		until = c.state.Until
	}
	state := audibleCooldownState{Until: until, Failures: failures}
	c.state = state
	c.pending = make(chan struct{})
	c.mu.Unlock()
	err = c.save(ctx, state)
	c.mu.Lock()
	if err != nil {
		c.storageErr = err
	}
	close(c.pending)
	c.pending = nil
	c.mu.Unlock()
	if err != nil {
		return &audibleCooldownStorageError{err: err}
	}
	return nil
}

func (c *audibleCoordinator) save(ctx context.Context, state audibleCooldownState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode Audible cooldown: %w", err)
	}
	if err := c.db.SetSetting(ctx, c.key, string(raw)); err != nil {
		return fmt.Errorf("persist Audible cooldown: %w", err)
	}
	return nil
}

func (c *audibleCoordinator) recordSuccess(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.persist:
	}
	defer func() { c.persist <- struct{}{} }()
	c.mu.Lock()
	if c.storageErr != nil {
		err := c.storageErr
		c.mu.Unlock()
		return &audibleCooldownStorageError{err: err}
	}
	if c.state.Failures == 0 || c.state.Until.After(time.Now()) {
		c.mu.Unlock()
		return nil
	}
	c.pending = make(chan struct{})
	c.mu.Unlock()
	err := c.save(ctx, audibleCooldownState{})
	c.mu.Lock()
	if err != nil {
		c.storageErr = err
	} else {
		c.state = audibleCooldownState{}
	}
	close(c.pending)
	c.pending = nil
	c.mu.Unlock()
	if err != nil {
		return &audibleCooldownStorageError{err: err}
	}
	return nil
}

func (c *audibleCoordinator) status() (time.Time, error, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state.Until, c.storageErr, c.pending != nil
}

type audibleCoordinatedTransport struct {
	base        http.RoundTripper
	coordinator *audibleCoordinator
}

func (t *audibleCoordinatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// The SDK also signs CDN and activation requests. Only doAPIRequest
	// supplies this Accept header, including on redirects.
	if req.Header.Get("x-adp-signature") == "" || req.Header.Get("Accept") != "application/json" {
		return t.base.RoundTrip(req)
	}
	if err := t.coordinator.wait(req.Context()); err != nil {
		return nil, err
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusOK {
		resp.Body = &audibleCoordinatedBody{
			ReadCloser: resp.Body, coordinator: t.coordinator,
			status: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After"),
		}
	}
	return resp, nil
}

type audibleCoordinatedBody struct {
	io.ReadCloser
	coordinator *audibleCoordinator
	status      int
	retryAfter  string
	done        bool
}

func (b *audibleCoordinatedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != io.EOF || b.done {
		return n, err
	}
	b.done = true
	// Persist even if the request context was cancelled after the complete
	// response arrived. A storage failure blocks subsequent signed requests.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if b.status == http.StatusTooManyRequests {
		err = b.coordinator.recordRateLimit(ctx, b.retryAfter)
	} else {
		err = b.coordinator.recordSuccess(ctx)
	}
	if err != nil {
		return n, err
	}
	return n, io.EOF
}
