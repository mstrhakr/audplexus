package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mstrhakr/audplexus/internal/audio"
	"github.com/mstrhakr/audplexus/internal/audnexus"
	"github.com/mstrhakr/audplexus/internal/database"
	"github.com/mstrhakr/audplexus/internal/logging"
	"github.com/mstrhakr/audplexus/internal/mediaserver"
	"github.com/mstrhakr/audplexus/internal/organizer"
	audible "github.com/mstrhakr/go-audible"
)

var dlLog = logging.Component("download")

// clientForASIN resolves the Audible client that owns a book by ASIN. With an
// AccountManager wired it routes to the owning account's client (falling back
// to the primary account for legacy/unstamped books); without one it returns
// the single configured client.
func (dm *DownloadManager) clientForASIN(ctx context.Context, asin string) (*audible.Client, error) {
	if dm.accounts != nil {
		return dm.accounts.clientForBook(ctx, asin)
	}
	if dm.client == nil {
		return nil, fmt.Errorf("no Audible client available")
	}
	return dm.client, nil
}

// SetAccountManager wires the multi-account manager for per-book download
// routing. Safe to leave unset.
func (dm *DownloadManager) SetAccountManager(m *AccountManager) { dm.accounts = m }

// DownloadManager handles the full audiobook pipeline:
// download → decrypt → enrich metadata → organize into library.
type DownloadManager struct {
	db          database.Database
	client      *audible.Client
	ffmpeg      *audio.FFmpeg
	audnexus    metadataEnricher
	organizer   *organizer.PlexOrganizer
	libraryDir  string
	downloadDir string
	outputFmt   string // "m4b" or "mp3"
	embedCover  bool

	// mediaServer is the legacy single-active backend (Plex or Emby). Still
	// used by reconcile and Settings UI rendering. Per-download fan-out
	// goes through `destinations` instead — that's the multi-destination
	// path that records per-(book, destination) state.
	mediaServer mediaserver.Backend

	// destinations runs the per-book post-organize fan-out across every
	// enabled library_destinations row. Replaces the single-backend call
	// from PR-0 in pipeline_stages.go. May be nil during early app boot
	// before destinations are wired; pipeline guards on nil.
	destinations *DestinationManager

	// accounts, when set, routes each book's download/decrypt to the Audible
	// client of its owning account. When nil, every book uses the single
	// `client` above (tests / legacy single-account installs).
	accounts *AccountManager

	// Pipeline concurrency settings
	downloadConcurrency int
	decryptConcurrency  int
	processConcurrency  int

	// Pipeline stage channels
	decryptQueue chan *pipelineItem
	processQueue chan *pipelineItem

	mu       sync.Mutex
	running  bool
	stopCh   chan struct{}
	cancelFn context.CancelFunc // cancels the context shared by all workers
	workerWg sync.WaitGroup     // tracks active worker goroutines
	fanOutWg sync.WaitGroup     // tracks post-organize fan-out goroutines

	pauseMu     sync.RWMutex
	paused      bool
	pauseReason string
	pausedAt    time.Time

	subMu       sync.Mutex
	subscribers map[int]chan DownloadEvent
	nextSubID   int

	pipeMu         sync.RWMutex
	activeByASIN   map[string]PipelineStateItem
	waitingDecrypt map[string]PipelineStateItem
	waitingMoving  map[string]PipelineStateItem

	// cancelMu guards activeCancels and cancelTokenSeq. Each in-flight
	// pipeline stage registers a cancel func keyed by ASIN; the
	// user-facing Cancel-active endpoint looks up the func here to abort
	// a stuck download/decrypt/process. Tokens distinguish which stage
	// registered the entry so a late-firing defer from a prior stage
	// can't delete the current stage's slot.
	cancelMu       sync.Mutex
	activeCancels  map[string]activeCancel
	cancelTokenSeq uint64

	// convertMu guards convertingASINs so only one ConvertBook call runs per
	// book at a time; concurrent requests for the same ASIN are rejected
	// rather than racing on shared staging directories.
	convertMu       sync.Mutex
	convertingASINs map[string]struct{}
}

type metadataEnricher interface {
	EnrichMetadata(context.Context, *database.Book) (*audnexus.EnrichedBook, error)
}

// PipelineStateItem is a live in-memory view of one item in the pipeline.
type PipelineStateItem struct {
	ASIN         string    `json:"asin"`
	BookID       int64     `json:"book_id"`
	Title        string    `json:"title,omitempty"`
	Stage        string    `json:"stage"`
	Progress     float64   `json:"progress"`
	BytesWritten int64     `json:"bytes_written,omitempty"`
	TotalBytes   int64     `json:"total_bytes,omitempty"`
	Speed        float64   `json:"speed,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// WorkerPoolSnapshot describes one worker pool and its queue.
type WorkerPoolSnapshot struct {
	ID         string              `json:"id"`
	Label      string              `json:"label"`
	Workers    int                 `json:"workers"`
	Active     int                 `json:"active"`
	QueueDepth int                 `json:"queue_depth"`
	Waiting    []PipelineStateItem `json:"waiting"`
}

// PipelineSnapshot is the full runtime snapshot consumed by the web UI.
type PipelineSnapshot struct {
	Type             string                   `json:"type"`
	Pools            []WorkerPoolSnapshot     `json:"pools"`
	Items            []PipelineStateItem      `json:"items"`
	QueuePaused      bool                     `json:"queue_paused"`
	QueuePauseReason string                   `json:"queue_pause_reason,omitempty"`
	AccountCooldowns []AudibleAccountCooldown `json:"account_cooldowns,omitempty"`
}

// QueueState reports whether downloads are paused and why.
type QueueState struct {
	Paused   bool      `json:"paused"`
	Reason   string    `json:"reason,omitempty"`
	PausedAt time.Time `json:"paused_at,omitempty"`
}

// MediaServer returns the configured media-server backend (may be nil if
// none was wired up — pipeline calls are then no-ops).
func (dm *DownloadManager) MediaServer() mediaserver.Backend {
	return dm.mediaServer
}

// Destinations returns the multi-library-destination manager (may be nil).
// Used by the sync service to fan out the Library Scan phase across every
// enabled destination instead of only the legacy single backend.
func (dm *DownloadManager) Destinations() *DestinationManager {
	return dm.destinations
}

// SetEmbedCover updates the embed cover setting at runtime.
func (dm *DownloadManager) SetEmbedCover(v bool) {
	dm.mu.Lock()
	dm.embedCover = v
	dm.mu.Unlock()
}

// SetOutputFormat updates the output format setting at runtime.
// Accepted values are "m4b" and "mp3"; unknown values are ignored.
func (dm *DownloadManager) SetOutputFormat(v string) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v != "m4b" && v != "mp3" {
		return
	}
	dm.mu.Lock()
	dm.outputFmt = v
	dm.mu.Unlock()
}

// OutputFormat returns the current output format ("m4b" or "mp3").
func (dm *DownloadManager) OutputFormat() string {
	dm.mu.Lock()
	defer dm.mu.Unlock()
	if dm.outputFmt == "" {
		return "m4b"
	}
	return dm.outputFmt
}

// cancelToken identifies one registration for a given ASIN. Pipeline stages
// each get their own token so a late-firing unregister deferred by an
// earlier stage can't accidentally delete a later stage's entry.
type cancelToken uint64

// registerActiveCancel stores cancel under asin so CancelActiveDownload can
// reach it and returns a token the caller passes back to
// unregisterActiveCancel. If a previous registration is still in place for
// the same asin (e.g. a defer from a prior pipeline stage hadn't run yet),
// it is cancelled to avoid leaking the cancel func.
func (dm *DownloadManager) registerActiveCancel(asin string, cancel context.CancelFunc) cancelToken {
	if asin == "" {
		return 0
	}
	dm.cancelMu.Lock()
	if prev, ok := dm.activeCancels[asin]; ok {
		// Stale entry from a prior stage. Cancel it to release any
		// resources, then overwrite — this is defensive, the pipeline
		// shouldn't normally run two stages for one ASIN concurrently.
		prev.cancel()
	}
	dm.cancelTokenSeq++
	// Skip the 0 sentinel if the counter ever wraps. unregisterActiveCancel
	// treats token 0 as "no asin" so a wrapped value of 0 would silently
	// stop guarding against late defers.
	if dm.cancelTokenSeq == 0 {
		dm.cancelTokenSeq = 1
	}
	tok := cancelToken(dm.cancelTokenSeq)
	dm.activeCancels[asin] = activeCancel{token: tok, cancel: cancel}
	dm.cancelMu.Unlock()
	return tok
}

// unregisterActiveCancel removes the cancel func for asin only if the
// stored entry still matches the token returned by registerActiveCancel.
// This guards against a late defer from a previous stage clobbering the
// current stage's entry.
func (dm *DownloadManager) unregisterActiveCancel(asin string, tok cancelToken) bool {
	if asin == "" || tok == 0 {
		return false
	}
	dm.cancelMu.Lock()
	defer dm.cancelMu.Unlock()
	if cur, ok := dm.activeCancels[asin]; ok && cur.token == tok {
		delete(dm.activeCancels, asin)
		return true
	}
	return false
}

func (dm *DownloadManager) beginRateLimitRequeue(asin string, tok cancelToken) chan struct{} {
	dm.cancelMu.Lock()
	defer dm.cancelMu.Unlock()
	entry, ok := dm.activeCancels[asin]
	if !ok || entry.token != tok {
		return nil
	}
	entry.requeueDone = make(chan struct{})
	dm.activeCancels[asin] = entry
	return entry.requeueDone
}

func (dm *DownloadManager) finishRateLimitRequeue(asin string, tok cancelToken, done chan struct{}) {
	dm.cancelMu.Lock()
	defer dm.cancelMu.Unlock()
	entry, ok := dm.activeCancels[asin]
	if ok && entry.token == tok {
		delete(dm.activeCancels, asin)
	}
	close(done)
}

// CancelActiveDownload aborts the in-flight pipeline stage for the given
// ASIN by cancelling its context. Returns true if a cancel was issued,
// false if no active item matched. The pipeline stage handler is
// responsible for cleaning up partial files when its context is cancelled.
func (dm *DownloadManager) CancelActiveDownload(asin string) bool {
	if asin == "" {
		return false
	}
	for {
		dm.cancelMu.Lock()
		entry, ok := dm.activeCancels[asin]
		if !ok {
			dm.cancelMu.Unlock()
			return false
		}
		if entry.requeueDone != nil {
			done := entry.requeueDone
			dm.cancelMu.Unlock()
			<-done
			continue
		}
		delete(dm.activeCancels, asin)
		dm.cancelMu.Unlock()
		entry.cancel()
		return true
	}
}

// activeCancel pairs a registered CancelFunc with a generation token so
// unregisterActiveCancel only deletes its own entry, never one belonging
// to a later pipeline stage for the same ASIN.
type activeCancel struct {
	token       cancelToken
	cancel      context.CancelFunc
	requeueDone chan struct{}
}

// pipelineItem represents work moving through the pipeline stages.
type pipelineItem struct {
	BookID        int64
	ASIN          string
	Title         string
	DownloadItem  *database.DownloadQueue
	DecryptedPath string

	// Metadata prefetch payload (started during decrypt stage).
	Book       *database.Book
	Enriched   *audnexus.EnrichedBook
	BookErr    error
	EnrichErr  error
	EnrichDone chan struct{}
}

// DownloadEvent is emitted during the pipeline for progress tracking.
type DownloadEvent struct {
	ASIN         string  `json:"asin"`
	BookID       int64   `json:"book_id"`
	Title        string  `json:"title,omitempty"`
	Type         string  `json:"type"`  // "started", "progress", "complete", "failed", "paused", "resumed"
	Stage        string  `json:"stage"` // "downloading", "decrypting", "processing", "complete"
	Progress     float64 `json:"progress"`
	BytesWritten int64   `json:"bytes_written"`
	TotalBytes   int64   `json:"total_bytes"`
	Speed        float64 `json:"speed,omitempty"` // bytes per second
	QueueDepth   int     `json:"queue_depth,omitempty"`
	QueueItem    bool    `json:"queue_item,omitempty"`
	QueueID      int64   `json:"queue_id,omitempty"`
	Priority     int     `json:"priority,omitempty"`
	Error        string  `json:"error,omitempty"`
}

func (dm *DownloadManager) AccountCooldowns() []AudibleAccountCooldown {
	if dm.accounts == nil {
		return nil
	}
	return dm.accounts.Cooldowns()
}

// Pause stops workers from claiming new queue items.
func (dm *DownloadManager) Pause(reason string) bool {
	dm.pauseMu.Lock()
	if dm.paused {
		dm.pauseMu.Unlock()
		return false
	}
	if reason == "" {
		reason = "queue paused"
	}
	dm.paused = true
	dm.pauseReason = reason
	dm.pausedAt = time.Now()
	dm.pauseMu.Unlock()

	dlLog.Warn().Str("reason", reason).Msg("download queue paused")
	dm.emit(DownloadEvent{Type: "paused", Stage: "queue", Error: reason})
	return true
}

// Resume allows workers to claim pending queue items again.
func (dm *DownloadManager) Resume() bool {
	dm.pauseMu.Lock()
	if !dm.paused {
		dm.pauseMu.Unlock()
		return false
	}
	dm.paused = false
	dm.pauseReason = ""
	dm.pausedAt = time.Time{}
	dm.pauseMu.Unlock()

	dlLog.Info().Msg("download queue resumed")
	dm.emit(DownloadEvent{Type: "resumed", Stage: "queue"})
	return true
}

// QueueState returns the current queue pause state.
func (dm *DownloadManager) QueueState() QueueState {
	dm.pauseMu.RLock()
	defer dm.pauseMu.RUnlock()

	state := QueueState{
		Paused: dm.paused,
		Reason: dm.pauseReason,
	}
	if dm.paused {
		state.PausedAt = dm.pausedAt
	}
	return state
}

func (dm *DownloadManager) isPaused() bool {
	dm.pauseMu.RLock()
	defer dm.pauseMu.RUnlock()
	return dm.paused
}

func (dm *DownloadManager) pauseForPermissionError(err error, stage string) {
	if !isPermissionError(err) {
		return
	}
	msg := "permission error while " + stage + "; fix volume/file permissions and resume the queue"
	if dm.Pause(msg) {
		dlLog.Warn().Err(err).Str("stage", stage).Msg("queue auto-paused after permission error")
	}
}

func (dm *DownloadManager) requeueClaimedDownload(ctx context.Context, item *database.DownloadQueue) {
	if item == nil {
		return
	}
	if item.Status.IsReorganize() {
		item.Status = database.DownloadStatusReorganize
	} else {
		item.Status = database.DownloadStatusPending
	}
	item.StartedAt = nil
	if err := dm.db.UpdateDownload(ctx, item); err != nil {
		dlLog.Warn().Err(err).Int64("queue_id", item.ID).Msg("failed to requeue claimed download while paused")
	}
}

// NewDownloadManager creates a new download manager with the full processing pipeline.
func NewDownloadManager(
	db database.Database,
	client *audible.Client,
	ffmpeg *audio.FFmpeg,
	anClient *audnexus.Client,
	org *organizer.PlexOrganizer,
	libraryDir string,
	downloadDir string,
	outputFmt string,
	embedCover bool,
	downloadConcurrency int,
	decryptConcurrency int,
	processConcurrency int,
	mediaSvr mediaserver.Backend,
	destinations *DestinationManager,
) *DownloadManager {
	numCPU := runtime.NumCPU()

	// Auto-detect download concurrency (I/O bound, can be higher)
	if downloadConcurrency <= 0 {
		downloadConcurrency = numCPU
		if downloadConcurrency < 2 {
			downloadConcurrency = 2
		}
		if downloadConcurrency > 6 {
			downloadConcurrency = 6
		}
	}

	// Auto-detect decrypt concurrency (CPU bound, use fewer cores)
	if decryptConcurrency <= 0 {
		decryptConcurrency = numCPU / 2
		if decryptConcurrency < 1 {
			decryptConcurrency = 1
		}
		if decryptConcurrency > 4 {
			decryptConcurrency = 4
		}
	}

	// Auto-detect process concurrency (mixed I/O and CPU)
	if processConcurrency <= 0 {
		processConcurrency = numCPU / 2
		if processConcurrency < 1 {
			processConcurrency = 1
		}
		if processConcurrency > 2 {
			processConcurrency = 2
		}
	}

	dlLog.Info().
		Int("num_cpu", numCPU).
		Int("download_workers", downloadConcurrency).
		Int("decrypt_workers", decryptConcurrency).
		Int("process_workers", processConcurrency).
		Msg("pipeline concurrency configured")

	if outputFmt == "" {
		outputFmt = "m4b"
	}

	return &DownloadManager{
		db:                  db,
		client:              client,
		ffmpeg:              ffmpeg,
		audnexus:            anClient,
		organizer:           org,
		libraryDir:          libraryDir,
		downloadDir:         downloadDir,
		outputFmt:           outputFmt,
		embedCover:          embedCover,
		mediaServer:         mediaSvr,
		destinations:        destinations,
		downloadConcurrency: downloadConcurrency,
		decryptConcurrency:  decryptConcurrency,
		processConcurrency:  processConcurrency,
		decryptQueue:        make(chan *pipelineItem, 100),
		processQueue:        make(chan *pipelineItem, 100),
		stopCh:              make(chan struct{}),
		subscribers:         make(map[int]chan DownloadEvent),
		activeByASIN:        make(map[string]PipelineStateItem),
		waitingDecrypt:      make(map[string]PipelineStateItem),
		waitingMoving:       make(map[string]PipelineStateItem),
		convertingASINs:     make(map[string]struct{}),
		activeCancels:       make(map[string]activeCancel),
	}
}

// Subscribe returns a channel that receives pipeline events and an ID to unsubscribe.
func (dm *DownloadManager) Subscribe() (int, <-chan DownloadEvent) {
	dm.subMu.Lock()
	defer dm.subMu.Unlock()
	id := dm.nextSubID
	dm.nextSubID++
	ch := make(chan DownloadEvent, 32)
	dm.subscribers[id] = ch
	return id, ch
}

// Unsubscribe removes a subscriber and closes its channel.
func (dm *DownloadManager) Unsubscribe(id int) {
	dm.subMu.Lock()
	defer dm.subMu.Unlock()
	if ch, ok := dm.subscribers[id]; ok {
		close(ch)
		delete(dm.subscribers, id)
	}
}

func (dm *DownloadManager) emit(event DownloadEvent) {
	dm.updatePipelineState(event)

	dm.subMu.Lock()
	defer dm.subMu.Unlock()
	for _, ch := range dm.subscribers {
		select {
		case ch <- event:
		default:
			// Drop if subscriber is slow
		}
	}
}

// PipelineSnapshot builds a runtime view of worker pools, active items, and waiting queues.
func (dm *DownloadManager) PipelineSnapshot(ctx context.Context) PipelineSnapshot {
	pendingStatus := database.DownloadStatusPending
	pending, _ := dm.db.ListDownloads(ctx, &pendingStatus)

	pendingItems := make([]PipelineStateItem, 0, len(pending))
	for _, p := range pending {
		title := p.ASIN
		if b, err := dm.db.GetBook(ctx, p.BookID); err == nil && b != nil && b.Title != "" {
			title = b.Title
		}
		pendingItems = append(pendingItems, PipelineStateItem{
			ASIN:      p.ASIN,
			BookID:    p.BookID,
			Title:     title,
			Stage:     "queued",
			Progress:  p.Progress,
			UpdatedAt: p.UpdatedAt,
		})
	}
	sort.Slice(pendingItems, func(i, j int) bool {
		return pendingItems[i].UpdatedAt.Before(pendingItems[j].UpdatedAt)
	})

	dm.pipeMu.RLock()
	active := copyAndSortStateItems(dm.activeByASIN)
	waitDecrypt := copyAndSortStateItems(dm.waitingDecrypt)
	waitMoving := copyAndSortStateItems(dm.waitingMoving)
	dm.pipeMu.RUnlock()

	activeDownloading := 0
	activeDecrypting := 0
	activeMoving := 0
	for _, it := range active {
		switch it.Stage {
		case "downloading":
			activeDownloading++
		case "decrypting":
			activeDecrypting++
		case "moving", "processing":
			activeMoving++
		}
	}

	for i := range pendingItems {
		pendingItems[i].Progress = 0
	}

	items := make([]PipelineStateItem, 0, len(active)+len(pendingItems)+len(waitDecrypt)+len(waitMoving))
	items = append(items, active...)
	items = append(items, pendingItems...)
	items = append(items, waitDecrypt...)
	items = append(items, waitMoving...)
	queue := dm.QueueState()

	return PipelineSnapshot{
		Type:             "pool_state",
		QueuePaused:      queue.Paused,
		QueuePauseReason: queue.Reason,
		AccountCooldowns: dm.AccountCooldowns(),
		Pools: []WorkerPoolSnapshot{
			{
				ID:         "download",
				Label:      "Download",
				Workers:    dm.downloadConcurrency,
				Active:     activeDownloading,
				QueueDepth: len(pendingItems),
				Waiting:    pendingItems,
			},
			{
				ID:         "decrypt",
				Label:      "Decrypt",
				Workers:    dm.decryptConcurrency,
				Active:     activeDecrypting,
				QueueDepth: len(waitDecrypt),
				Waiting:    waitDecrypt,
			},
			{
				ID:         "moving",
				Label:      "Moving",
				Workers:    dm.processConcurrency,
				Active:     activeMoving,
				QueueDepth: len(waitMoving),
				Waiting:    waitMoving,
			},
		},
		Items: items,
	}
}

// ActivePipelineItems returns a snapshot of in-progress pipeline work.
func (dm *DownloadManager) ActivePipelineItems() []PipelineStateItem {
	dm.pipeMu.RLock()
	defer dm.pipeMu.RUnlock()
	return copyAndSortStateItems(dm.activeByASIN)
}

func copyAndSortStateItems(src map[string]PipelineStateItem) []PipelineStateItem {
	items := make([]PipelineStateItem, 0, len(src))
	for _, it := range src {
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].UpdatedAt.Equal(items[j].UpdatedAt) {
			return items[i].ASIN < items[j].ASIN
		}
		return items[i].UpdatedAt.Before(items[j].UpdatedAt)
	})
	return items
}

func (dm *DownloadManager) updatePipelineState(event DownloadEvent) {
	if event.ASIN == "" {
		return
	}

	dm.pipeMu.Lock()
	defer dm.pipeMu.Unlock()

	build := func(stage string) PipelineStateItem {
		existing := dm.activeByASIN[event.ASIN]
		if existing.ASIN == "" {
			existing = dm.waitingDecrypt[event.ASIN]
		}
		if existing.ASIN == "" {
			existing = dm.waitingMoving[event.ASIN]
		}
		title := event.Title
		if title == "" {
			title = existing.Title
		}
		progress := event.Progress
		if progress == 0 && existing.Progress > 0 && event.Type != "started" {
			progress = existing.Progress
		}
		return PipelineStateItem{
			ASIN:         event.ASIN,
			BookID:       event.BookID,
			Title:        title,
			Stage:        stage,
			Progress:     progress,
			BytesWritten: event.BytesWritten,
			TotalBytes:   event.TotalBytes,
			Speed:        event.Speed,
			UpdatedAt:    time.Now(),
		}
	}

	clear := func() {
		delete(dm.activeByASIN, event.ASIN)
		delete(dm.waitingDecrypt, event.ASIN)
		delete(dm.waitingMoving, event.ASIN)
	}

	switch event.Type {
	case "failed", "complete", "cancelled", "deferred":
		clear()
		return
	}

	stage := strings.TrimSpace(event.Stage)
	if stage == "" {
		if event.Type == "started" {
			stage = "downloading"
		} else {
			return
		}
	}

	switch stage {
	case "waiting_decrypt":
		delete(dm.activeByASIN, event.ASIN)
		dm.waitingDecrypt[event.ASIN] = build(stage)
	case "waiting_moving":
		delete(dm.activeByASIN, event.ASIN)
		dm.waitingMoving[event.ASIN] = build(stage)
	case "downloading", "decrypting", "processing", "moving":
		delete(dm.waitingDecrypt, event.ASIN)
		delete(dm.waitingMoving, event.ASIN)
		dm.activeByASIN[event.ASIN] = build(stage)
	case "complete":
		clear()
	default:
		delete(dm.waitingDecrypt, event.ASIN)
		delete(dm.waitingMoving, event.ASIN)
		dm.activeByASIN[event.ASIN] = build(stage)
	}
}

// Start begins processing the download queue.
func (dm *DownloadManager) Start(ctx context.Context) {
	dm.mu.Lock()
	if dm.running {
		dm.mu.Unlock()
		return
	}
	dm.running = true
	dm.stopCh = make(chan struct{})
	dm.decryptQueue = make(chan *pipelineItem, 100)
	dm.processQueue = make(chan *pipelineItem, 100)

	// Derive a cancellable context so StopAndWait can interrupt in-flight work.
	workerCtx, cancel := context.WithCancel(ctx)
	dm.cancelFn = cancel
	dm.mu.Unlock()

	dm.reconcileStatuses(workerCtx)
	dm.reconcileLibraryFiles(workerCtx)
	dm.cleanupOrphanedFiles(workerCtx)

	// Start worker pools for each pipeline stage
	for i := 0; i < dm.downloadConcurrency; i++ {
		dm.workerWg.Add(1)
		go func(id int) {
			defer dm.workerWg.Done()
			dm.downloadWorker(workerCtx, id)
		}(i + 1)
	}
	for i := 0; i < dm.decryptConcurrency; i++ {
		dm.workerWg.Add(1)
		go func(id int) {
			defer dm.workerWg.Done()
			dm.decryptWorker(workerCtx, id)
		}(i + 1)
	}
	for i := 0; i < dm.processConcurrency; i++ {
		dm.workerWg.Add(1)
		go func(id int) {
			defer dm.workerWg.Done()
			dm.processWorker(workerCtx, id)
		}(i + 1)
	}

	dlLog.Info().
		Int("download_workers", dm.downloadConcurrency).
		Int("decrypt_workers", dm.decryptConcurrency).
		Int("process_workers", dm.processConcurrency).
		Msg("pipeline workers started")
}

func (dm *DownloadManager) reconcileLibraryFiles(ctx context.Context) {
	updated, err := reconcileExistingAudiobookFiles(ctx, dm.db, dm.libraryDir)
	if err != nil {
		dlLog.Warn().Err(err).Msg("reconcile: failed to scan existing audiobook files")
		return
	}
	if updated > 0 {
		dlLog.Info().Int("books_reconciled", updated).Msg("reconcile: reconciled library files against disk")
	}
}

// reconcileStatuses fixes book statuses that are out of sync with their download queue entries.
// On startup, books stuck in transitional states (downloading, decrypting, processing) with
// no active download are reset to queued so they get reprocessed.
func (dm *DownloadManager) reconcileStatuses(ctx context.Context) {
	fixed := 0
	cleaned := 0

	// Find books that completed the full pipeline (have a FilePath) but are stuck in a non-complete state
	completeStatus := database.DownloadStatusComplete
	completedDownloads, err := dm.db.ListDownloads(ctx, &completeStatus)
	if err != nil {
		dlLog.Error().Err(err).Msg("reconcile: failed to list completed downloads")
		return
	}
	for _, dl := range completedDownloads {
		book, err := dm.db.GetBook(ctx, dl.BookID)
		if err != nil || book == nil {
			continue
		}
		// Only mark complete if the file actually exists on disk (full pipeline finished)
		if book.Status == database.BookStatusComplete {
			continue
		}
		if book.FilePath != "" {
			if _, err := os.Stat(book.FilePath); err == nil {
				dlLog.Info().Str("asin", book.ASIN).Str("old_status", string(book.Status)).Msg("reconcile: book file exists, marking complete")
				_ = dm.db.UpdateBookStatus(ctx, book.ID, database.BookStatusComplete)
				fixed++
				continue
			}
		}
	}

	// Reset download queue entries stuck in "active" status (likely from crash)
	activeStatus := database.DownloadStatusActive
	activeDownloads, err := dm.db.ListDownloads(ctx, &activeStatus)
	if err != nil {
		dlLog.Error().Err(err).Msg("reconcile: failed to list active downloads")
		return
	}
	reorgInProgressStatus := database.DownloadStatusReorganizing
	reorgInProgress, err := dm.db.ListDownloads(ctx, &reorgInProgressStatus)
	if err != nil {
		dlLog.Error().Err(err).Msg("reconcile: failed to list reorganizing downloads")
		return
	}

	// Reset all active downloads to pending on startup (they'll be retried)
	for _, dl := range activeDownloads {
		dlLog.Info().Str("asin", dl.ASIN).Msg("reconcile: resetting stuck active download to pending")
		dl.Status = database.DownloadStatusPending
		dl.StartedAt = nil
		dl.Progress = 0
		_ = dm.db.UpdateDownload(ctx, &dl)

		// Clean up any partial files from the interrupted download
		dm.cleanupDownloadFiles(dl.ASIN)
		cleaned++
	}

	for _, dl := range reorgInProgress {
		dlLog.Info().Str("asin", dl.ASIN).Msg("reconcile: resetting stuck reorganizing download to reorganize")
		dl.Status = database.DownloadStatusReorganize
		dl.StartedAt = nil
		dl.Progress = 0
		_ = dm.db.UpdateDownload(ctx, &dl)
	}

	activeBookIDs := make(map[int64]bool)
	for _, dl := range activeDownloads {
		activeBookIDs[dl.BookID] = true
	}

	// Reset books stuck in transitional states (downloading/decrypting/processing)
	for _, status := range []database.BookStatus{
		database.BookStatusDownloading,
		database.BookStatusDecrypting,
		database.BookStatusProcessing,
	} {
		stuckBooks, _, err := dm.db.ListBooks(ctx, database.BookFilter{Status: &status, Limit: 1000})
		if err != nil {
			dlLog.Error().Err(err).Str("status", string(status)).Msg("reconcile: failed to list stuck books")
			continue
		}
		for _, book := range stuckBooks {
			dlLog.Info().Str("asin", book.ASIN).Str("status", string(status)).Msg("reconcile: resetting stuck book to queued")
			_ = dm.db.UpdateBookStatus(ctx, book.ID, database.BookStatusQueued)
			fixed++
		}
	}

	if fixed > 0 || cleaned > 0 {
		dlLog.Info().Int("books_fixed", fixed).Int("files_cleaned", cleaned).Msg("reconcile: corrected statuses and cleaned files on startup")
	}
}

// Stop signals workers to stop (non-blocking).
func (dm *DownloadManager) Stop() {
	dm.mu.Lock()
	defer dm.mu.Unlock()
	if dm.running {
		close(dm.stopCh)
		if dm.cancelFn != nil {
			dm.cancelFn()
		}
		dm.running = false
	}
}

// StopAndWait cancels all in-flight work and blocks until every worker and
// post-organize fan-out goroutine exits.
func (dm *DownloadManager) StopAndWait() {
	dm.Stop()
	dm.workerWg.Wait()
	dm.fanOutWg.Wait()
	dlLog.Info().Msg("all pipeline workers stopped")
}

// downloadWorker polls the database for pending downloads and processes them.
func (dm *DownloadManager) downloadWorker(ctx context.Context, workerID int) {
	log := dlLog.WithField("worker", fmt.Sprintf("download-%d", workerID))
	log.Debug().Msg("download worker started")

	for {
		if dm.isPaused() {
			time.Sleep(2 * time.Second)
			continue
		}

		select {
		case <-ctx.Done():
			log.Info().Msg("download worker stopping: context cancelled")
			return
		case <-dm.stopCh:
			log.Info().Msg("download worker stopping: stop signal")
			return
		default:
			// Get next pending download from database
			var item *database.DownloadQueue
			var err error
			if dm.accounts == nil {
				item, err = dm.db.GetNextPendingDownload(ctx)
			} else {
				item, err = dm.db.GetNextPendingDownloadForAccounts(ctx, dm.accounts.downloadAccountFilter())
			}
			if err != nil {
				log.Error().Err(err).Msg("failed to get next download")
				time.Sleep(5 * time.Second)
				continue
			}
			if item == nil {
				log.Trace().Msg("no pending downloads, sleeping")
				time.Sleep(10 * time.Second)
				continue
			}

			if dm.isPaused() {
				dm.requeueClaimedDownload(ctx, item)
				time.Sleep(2 * time.Second)
				continue
			}

			// Process the download stage only
			dm.handleDownloadStage(ctx, item)
		}
	}
}

// decryptWorker processes items from the decrypt queue.
func (dm *DownloadManager) decryptWorker(ctx context.Context, workerID int) {
	log := dlLog.WithField("worker", fmt.Sprintf("decrypt-%d", workerID))
	log.Debug().Msg("decrypt worker started")

	for {
		select {
		case <-ctx.Done():
			log.Info().Msg("decrypt worker stopping: context cancelled")
			return
		case <-dm.stopCh:
			log.Info().Msg("decrypt worker stopping: stop signal")
			return
		case item := <-dm.decryptQueue:
			dm.handleDecryptStage(ctx, item)
		}
	}
}

// processWorker processes items from the process queue.
func (dm *DownloadManager) processWorker(ctx context.Context, workerID int) {
	log := dlLog.WithField("worker", fmt.Sprintf("process-%d", workerID))
	log.Debug().Msg("process worker started")

	for {
		select {
		case <-ctx.Done():
			log.Info().Msg("process worker stopping: context cancelled")
			return
		case <-dm.stopCh:
			log.Info().Msg("process worker stopping: stop signal")
			return
		case item := <-dm.processQueue:
			dm.handleProcessStage(ctx, item)
		}
	}
}

// failItem marks both the download queue entry and book as failed.
func (dm *DownloadManager) failItem(ctx context.Context, item *database.DownloadQueue, title string, err error) {
	now := time.Now()
	item.Status = database.DownloadStatusFailed
	item.Error = err.Error()
	item.CompletedAt = &now
	_ = dm.db.UpdateDownload(ctx, item)
	_ = dm.db.UpdateBookStatus(ctx, item.BookID, database.BookStatusFailed)
	dm.emit(DownloadEvent{ASIN: item.ASIN, BookID: item.BookID, Title: title, Type: "failed", Stage: "downloading", Error: err.Error()})
	dm.pauseForPermissionError(err, "processing downloads")
}

func (dm *DownloadManager) deferRateLimitedDownload(item *database.DownloadQueue, title string, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := dm.db.RequeueRateLimitedDownload(ctx, item, reason); err != nil {
		dlLog.Error().Err(err).Int64("queue_id", item.ID).Msg("failed to preserve rate-limited download")
		dm.Pause("failed to preserve a rate-limited download; check database and restart")
		return
	}
	dm.emit(DownloadEvent{ASIN: item.ASIN, BookID: item.BookID, Title: title, Type: "deferred", Stage: "queued", Error: reason, QueueID: item.ID, Priority: item.Priority})
}

// downloadInfo holds the decryption keys saved alongside the downloaded file.
type downloadInfo struct {
	ContentType string `json:"content_type"`
	Key         string `json:"key"`
	IV          string `json:"iv"`
}

// decryptBook reads the download info JSON and decrypts the encrypted audiobook file.
func (dm *DownloadManager) decryptBook(ctx context.Context, item *pipelineItem, enriched *audnexus.EnrichedBook) (string, error) {
	if dm.ffmpeg == nil {
		return "", fmt.Errorf("ffmpeg not available")
	}
	if item == nil {
		return "", fmt.Errorf("nil pipeline item")
	}
	if enriched == nil {
		return "", fmt.Errorf("nil metadata")
	}

	asin := item.ASIN
	bookID := item.BookID
	bookTitle := item.Title

	// Read the download info JSON
	infoPath := filepath.Join(dm.downloadDir, asin+".json")
	infoData, err := os.ReadFile(infoPath)
	if err != nil {
		return "", fmt.Errorf("read download info: %w", err)
	}

	var info downloadInfo
	if err := json.Unmarshal(infoData, &info); err != nil {
		return "", fmt.Errorf("parse download info: %w", err)
	}

	// Determine input file path
	inputExt := ".aax"
	if info.Key != "" && info.IV != "" {
		inputExt = ".aaxc"
	}
	inputPath := filepath.Join(dm.downloadDir, asin+inputExt)

	// Output as m4b (decrypted container copy)
	outputPath := filepath.Join(dm.downloadDir, asin+".m4b")
	meta, _ := dm.metadataWithOptionalCover(ctx, asin, enriched)

	// Use file size as a stable denominator for decrypt progress.
	var totalInputBytes int64
	if st, statErr := os.Stat(inputPath); statErr == nil {
		totalInputBytes = st.Size()
	}

	var lastEmit time.Time
	var lastLogPct int
	progressEmit := func(info audio.ProgressInfo) {
		now := time.Now()
		if now.Sub(lastEmit) < 500*time.Millisecond && info.Progress != "end" {
			return
		}
		lastEmit = now

		progress := 0.0
		if totalInputBytes > 0 && info.TotalSize > 0 {
			progress = float64(info.TotalSize) / float64(totalInputBytes)
			if progress > 1 {
				progress = 1
			}
		}

		speed := parseFFmpegSpeed(info.Speed)
		pct := int(progress * 100)
		if pct/10 > lastLogPct/10 {
			evt := dlLog.Info().
				Str("asin", asin).
				Int("pct", pct).
				Str("stage", "decrypting")

			if info.OutTime != "" && info.OutTime != "N/A" {
				evt = evt.Str("out_time", info.OutTime)
			}
			if speed > 0 {
				evt = evt.Float64("speed", speed)
			}

			evt.Msg("ffmpeg progress")
			lastLogPct = pct
		}

		dm.emit(DownloadEvent{
			ASIN:         asin,
			BookID:       bookID,
			Title:        bookTitle,
			Type:         "progress",
			Stage:        "decrypting",
			Progress:     progress,
			BytesWritten: info.TotalSize,
			TotalBytes:   totalInputBytes,
			Speed:        speed,
		})
	}
	if info.Key != "" && info.IV != "" {
		if err := dm.ffmpeg.DecryptAAXCWithMetadata(inputPath, outputPath, info.Key, info.IV, meta, progressEmit); err != nil {
			return "", err
		}
	} else {
		// Need activation bytes for AAX — use the book's owning account.
		client, err := dm.clientForASIN(ctx, asin)
		if err != nil {
			return "", err
		}
		activationResp, err := client.GetActivationBytes(ctx)
		if err != nil {
			return "", fmt.Errorf("get activation bytes: %w", err)
		}
		if err := dm.ffmpeg.DecryptAAXWithMetadata(inputPath, outputPath, activationResp.ActivationBytes, meta, progressEmit); err != nil {
			return "", err
		}
	}

	return outputPath, nil
}

func (dm *DownloadManager) metadataWithOptionalCover(ctx context.Context, asin string, enriched *audnexus.EnrichedBook) (audio.Metadata, string) {
	meta := enriched.ToAudioMetadata()
	// Resolve the user's chosen profile, then override to Audiobook-rich
	// when an ABS destination is enabled — ABS reads series/asin freeform
	// atoms to auto-group books, so the Basic default would silently
	// degrade the ABS experience.
	meta.Profile = resolveTagProfileForDownload(ctx, dm.db, audio.ResolveTagProfile(ctx, dm.db))

	dm.mu.Lock()
	wantCover := dm.embedCover
	dm.mu.Unlock()
	if !wantCover {
		return meta, ""
	}

	coverPath, err := dm.downloadCoverToTemp(ctx, enriched.CoverURL(), asin)
	if err != nil {
		dlLog.Warn().Err(err).Str("asin", asin).Msg("cover prefetch failed; continuing without embedded cover")
		return meta, ""
	}
	if coverPath != "" {
		meta.CoverPath = coverPath
	}
	return meta, coverPath
}

func (dm *DownloadManager) downloadCoverToTemp(ctx context.Context, coverURL, asin string) (string, error) {
	if coverURL == "" {
		return "", nil
	}

	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, coverURL, nil)
	if err != nil {
		return "", err
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("cover download returned status %d", resp.StatusCode)
	}

	path := filepath.Join(dm.downloadDir, asin+".cover.jpg")
	out, err := os.Create(path)
	if err != nil {
		return "", err
	}
	defer out.Close()

	if _, err := io.Copy(out, io.LimitReader(resp.Body, 10*1024*1024)); err != nil {
		return "", err
	}

	return path, nil
}

func parseFFmpegSpeed(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "N/A" {
		return 0
	}
	raw = strings.TrimSuffix(raw, "x")
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

// cleanupDownloadFiles removes intermediate files after successful processing.
func (dm *DownloadManager) cleanupDownloadFiles(asin string) {
	// Clean up all intermediate files including tagged versions
	patterns := []string{
		asin + ".aax",
		asin + ".aaxc",
		asin + ".json",
		asin + ".cover.jpg",
		asin + ".m4b",
		asin + ".m4b.tagged.m4b",
		asin + ".m4b.tagged",
	}

	for _, filename := range patterns {
		p := filepath.Join(dm.downloadDir, filename)
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			dlLog.Debug().Err(err).Str("path", p).Msg("cleanup: failed to remove file")
		}
	}
}

// cleanupOrphanedFiles removes leftover files in downloads directory that don't have active downloads.
func (dm *DownloadManager) cleanupOrphanedFiles(ctx context.Context) {
	entries, err := os.ReadDir(dm.downloadDir)
	if err != nil {
		dlLog.Warn().Err(err).Msg("cleanup: failed to read download directory")
		return
	}

	// Get all active and pending ASINs
	activeASINs := make(map[string]bool)

	for _, status := range []database.DownloadStatus{
		database.DownloadStatusPending,
		database.DownloadStatusActive,
		database.DownloadStatusReorganize,
		database.DownloadStatusReorganizing,
	} {
		downloads, err := dm.db.ListDownloads(ctx, &status)
		if err != nil {
			continue
		}
		for _, dl := range downloads {
			activeASINs[dl.ASIN] = true
		}
	}

	cleaned := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()

		// Extract ASIN from filename (before first dot)
		asin := name
		if idx := strings.Index(name, "."); idx != -1 {
			asin = name[:idx]
		}

		// Skip if this file belongs to an active/pending download
		if activeASINs[asin] {
			continue
		}

		// Check if file matches our temp file patterns
		if strings.HasSuffix(name, ".aax") ||
			strings.HasSuffix(name, ".aaxc") ||
			strings.HasSuffix(name, ".json") ||
			strings.HasSuffix(name, ".cover.jpg") ||
			strings.HasSuffix(name, ".m4b") ||
			strings.HasSuffix(name, ".tagged.m4b") ||
			strings.HasSuffix(name, ".tagged") {

			path := filepath.Join(dm.downloadDir, name)
			if err := os.Remove(path); err == nil {
				dlLog.Debug().Str("file", name).Msg("cleanup: removed orphaned file")
				cleaned++
			} else {
				dlLog.Debug().Err(err).Str("file", name).Msg("cleanup: failed to remove orphaned file")
			}
		}
	}

	if cleaned > 0 {
		dlLog.Info().Int("count", cleaned).Msg("cleanup: removed orphaned download files")
	}
}

// QueueBook adds a book to the download queue.
// The returned bool reports whether a new queue item was created.
func (dm *DownloadManager) QueueBook(ctx context.Context, bookID int64, asin string, priority int) (bool, error) {
	return dm.queueBook(ctx, bookID, asin, priority, false)
}

// QueueAutomaticBook queues a new book only if automatic downloads are enabled for it.
func (dm *DownloadManager) QueueAutomaticBook(ctx context.Context, bookID int64, asin string, priority int) (bool, error) {
	return dm.queueBook(ctx, bookID, asin, priority, true)
}

// QueueAutomaticBookByID loads and queues an eligible book without requiring its ASIN.
func (dm *DownloadManager) QueueAutomaticBookByID(ctx context.Context, bookID int64, priority int) (bool, error) {
	return dm.queueBook(ctx, bookID, "", priority, true)
}

func (dm *DownloadManager) queueBook(ctx context.Context, bookID int64, asin string, priority int, automatic bool) (bool, error) {
	book, err := dm.db.GetBook(ctx, bookID)
	if err != nil {
		return false, fmt.Errorf("load book: %w", err)
	}
	if book == nil {
		return false, fmt.Errorf("book %d not found", bookID)
	}
	if asin == "" {
		asin = book.ASIN
	}
	if automatic && (book.Status != database.BookStatusNew || book.ExcludeAutoDownload) {
		return false, nil
	}
	if changed, err := reconcileBookFromLibrary(ctx, dm.db, book, dm.libraryDir); err != nil {
		return false, fmt.Errorf("reconcile existing file: %w", err)
	} else if changed || (book != nil && book.Status == database.BookStatusComplete && book.FilePath != "") {
		dlLog.Debug().Str("asin", asin).Str("file_path", book.FilePath).Msg("book already exists on disk, skipping queue")
		return false, nil
	}

	item := &database.DownloadQueue{
		BookID:   bookID,
		ASIN:     asin,
		Priority: priority,
		Status:   database.DownloadStatusPending,
	}
	if automatic {
		return dm.db.EnqueueAutomaticDownload(ctx, item)
	}
	if err := dm.db.EnqueueDownload(ctx, item); err != nil {
		if errors.Is(err, database.ErrDownloadAlreadyQueued) {
			return false, nil
		}
		return false, fmt.Errorf("queue download: %w", err)
	}
	return true, nil
}

// QueueNewBooks queues all books with "new" status for download,
// limited to maxQueue entries. If maxQueue <= 0, queues all.
func (dm *DownloadManager) QueueNewBooks(ctx context.Context) (int, error) {
	return dm.QueueNewBooksLimit(ctx, 0) // 0 means unlimited (for backward compat)
}

// LibraryIsEmpty reports whether Audible books have been synced locally.
func (dm *DownloadManager) LibraryIsEmpty(ctx context.Context) (bool, error) {
	_, count, err := dm.db.ListBooks(ctx, database.BookFilter{Limit: 1})
	if err != nil {
		return false, fmt.Errorf("check local library: %w", err)
	}
	return count == 0, nil
}

// QueueAfterSync applies the configured auto-queue policy after a successful
// sync. Discovery mode also checks older pending discoveries whose release
// dates have passed.
func (dm *DownloadManager) QueueAfterSync(ctx context.Context, mode AutoQueueMode, added int) (int, error) {
	switch mode {
	case AutoQueueOff:
		return 0, nil
	case AutoQueueDiscovered:
		return dm.QueueDiscoveredBooks(ctx)
	case AutoQueueMissing:
		if added == 0 {
			return 0, nil
		}
		return dm.QueueNewBooks(ctx)
	default:
		return 0, fmt.Errorf("invalid auto-queue mode %q", mode)
	}
}

// QueueNewBooksLimit queues books with "new" status for download, respecting a limit.
// If limit <= 0, queues all new books.
func (dm *DownloadManager) QueueNewBooksLimit(ctx context.Context, limit int) (int, error) {
	dm.reconcileLibraryFiles(ctx)

	status := database.BookStatusNew
	excluded := false
	filter := database.BookFilter{Status: &status, ExcludeAutoDownload: &excluded, Limit: limit}
	books, _, err := dm.db.ListBooks(ctx, filter)
	if err != nil {
		return 0, err
	}

	queued := 0
	var queueErrors []error
	for _, book := range books {
		didQueue, err := dm.queueBook(ctx, book.ID, book.ASIN, 0, true)
		if err != nil {
			dlLog.Error().Err(err).Str("asin", book.ASIN).Msg("failed to queue book")
			queueErrors = append(queueErrors, fmt.Errorf("queue %s: %w", book.ASIN, err))
			continue
		}
		if didQueue {
			dlLog.Debug().Str("asin", book.ASIN).Str("title", book.Title).Msg("queued book for download")
			queued++
		}
	}
	return queued, errors.Join(queueErrors...)
}

// QueueDiscoveredBooks queues pending first-discovery records once their
// Audible release date is no longer in the future. Passing that date only
// permits an attempt; Audible remains authoritative about availability.
func (dm *DownloadManager) QueueDiscoveredBooks(ctx context.Context) (int, error) {
	status := database.BookStatusNew
	pending := true
	books, _, err := dm.db.ListBooks(ctx, database.BookFilter{
		Status: &status, AutoQueueDiscoveryPending: &pending,
	})
	if err != nil {
		return 0, fmt.Errorf("list pending discoveries: %w", err)
	}

	now := time.Now()
	queued := 0
	var queueErrors []error
	for _, book := range books {
		didQueue, err := dm.queueDiscoveredBook(ctx, book, now)
		if err != nil {
			dlLog.Error().Err(err).Str("asin", book.ASIN).Msg("failed to queue discovered book")
			queueErrors = append(queueErrors, fmt.Errorf("queue discovered book %s: %w", book.ASIN, err))
			continue
		}
		if didQueue {
			queued++
		}
	}
	return queued, errors.Join(queueErrors...)
}

func (dm *DownloadManager) QueueDiscoveredBookByID(ctx context.Context, bookID int64) (bool, error) {
	book, err := dm.db.GetBook(ctx, bookID)
	if err != nil {
		return false, fmt.Errorf("load discovered book: %w", err)
	}
	if book == nil {
		return false, fmt.Errorf("discovered book %d not found", bookID)
	}
	return dm.queueDiscoveredBook(ctx, *book, time.Now())
}

func (dm *DownloadManager) queueDiscoveredBook(ctx context.Context, book database.Book, now time.Time) (bool, error) {
	if !book.AutoQueueDiscoveryPending || book.Status != database.BookStatusNew ||
		book.ExcludeAutoDownload || book.ReleaseDate.After(now) {
		return false, nil
	}
	return dm.QueueAutomaticBookByID(ctx, book.ID, 0)
}

// RefillQueue checks if more books should be queued and queues them up to the limit.
// This should be called periodically or after downloads complete.
func (dm *DownloadManager) RefillQueue(ctx context.Context, queueLimit int) error {
	// Count pending/active downloads
	var activeCount int
	for _, status := range []database.DownloadStatus{
		database.DownloadStatusPending,
		database.DownloadStatusActive,
		database.DownloadStatusReorganize,
		database.DownloadStatusReorganizing,
	} {
		downloads, err := dm.db.ListDownloads(ctx, &status)
		if err != nil {
			return fmt.Errorf("list downloads: %w", err)
		}
		activeCount += len(downloads)
	}

	// If we're below the limit, queue more books
	if activeCount < queueLimit {
		spacesToFill := queueLimit - activeCount
		dm.QueueNewBooksLimit(ctx, spacesToFill)
	}

	return nil
}

// fileDownloadWriter implements audible.DownloadWriter, writing to a temp file.
type fileDownloadWriter struct {
	asin        string
	downloadDir string
	file        *os.File
	info        *audible.DownloadInfo
	onProgress  func(written, total int64)
}

func (w *fileDownloadWriter) OnStart(asin string, contentLength int64, info *audible.DownloadInfo) error {
	w.info = info

	// Determine file extension from content type
	ext := ".aax"
	licenseKeyStr := ""
	if info.LicenseResponse != nil && info.LicenseResponse.Key != "" {
		ext = ".aaxc"
		dlLog.Info().Str("asin", asin).Str("content_type", info.ContentType).Msg("AAXC license received, will save as .aaxc")
	} else {
		// Debug why we're not getting AAXC
		if info.LicenseResponse != nil {
			licenseKeyStr = info.LicenseResponse.Key
		}
		dlLog.Debug().
			Str("asin", asin).
			Str("content_type", info.ContentType).
			Bool("license_response_nil", info.LicenseResponse == nil).
			Str("license_key", licenseKeyStr).
			Msg("no AAXC credentials, downloading as AAX")
	}

	filePath := filepath.Join(w.downloadDir, asin+ext)
	f, err := os.Create(filePath)
	if err != nil {
		return fmt.Errorf("create download file: %w", err)
	}
	w.file = f

	// Save download info alongside the file for later decryption
	infoPath := filepath.Join(w.downloadDir, asin+".json")
	infoFile, err := os.Create(infoPath)
	if err != nil {
		w.file.Close()
		return fmt.Errorf("create info file: %w", err)
	}
	defer infoFile.Close()

	// Write info as JSON
	type voucherJSON struct {
		ContentType string `json:"content_type"`
		Key         string `json:"key,omitempty"`
		IV          string `json:"iv,omitempty"`
	}
	v := voucherJSON{ContentType: info.ContentType}
	if info.LicenseResponse != nil {
		v.Key = info.LicenseResponse.Key
		v.IV = info.LicenseResponse.IV
	}
	if err := json.NewEncoder(infoFile).Encode(v); err != nil {
		return fmt.Errorf("write info file: %w", err)
	}

	return nil
}

func (w *fileDownloadWriter) Write(p []byte) (n int, err error) {
	return w.file.Write(p)
}

func (w *fileDownloadWriter) OnProgress(bytesWritten, totalBytes int64) error {
	if w.onProgress != nil {
		w.onProgress(bytesWritten, totalBytes)
	}
	return nil
}

func (w *fileDownloadWriter) OnComplete() error {
	if w.file != nil {
		return w.file.Close()
	}
	return nil
}

// Cleanup closes the file handle without marking the download as complete.
// Called when the download fails to ensure the handle is released before removing files.
func (w *fileDownloadWriter) Cleanup() {
	if w.file != nil {
		w.file.Close()
		w.file = nil
	}
}

// formatBytes returns a human-readable byte size string.
func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
