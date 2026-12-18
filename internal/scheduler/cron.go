package scheduler

import (
	"context"
	"errors"
	"sync"

	"github.com/mstrhakr/audplexus/internal/library"
	"github.com/mstrhakr/audplexus/internal/logging"
	"github.com/robfig/cron/v3"
)

var schedLog = logging.Component("scheduler")

// Scheduler manages periodic tasks using cron expressions.
//
// mu guards syncEntry, syncMode, and autoQueue. These are configured at
// startup and can also be reconfigured live from the web settings handler,
// so reads in runSync (driven by the cron goroutine) and writes from the
// setters can race without it.
type Scheduler struct {
	mu        sync.Mutex
	cron      *cron.Cron
	syncSvc   *library.SyncService
	dlMgr     *library.DownloadManager
	syncEntry cron.EntryID
	syncMode  library.SyncMode
	autoQueue library.AutoQueueMode
}

// New creates a new scheduler.
func New(syncSvc *library.SyncService, dlMgr *library.DownloadManager) *Scheduler {
	return &Scheduler{
		cron:      cron.New(),
		syncSvc:   syncSvc,
		dlMgr:     dlMgr,
		syncMode:  library.SyncModeFull, // default: full sync for backward compatibility
		autoQueue: library.AutoQueueOff,
	}
}

// SetAutoQueueNew controls whether scheduled sync automatically queues new books.
func (s *Scheduler) SetAutoQueueNew(enabled bool) {
	mode := library.AutoQueueOff
	if enabled {
		mode = library.AutoQueueMissing
	}
	s.SetAutoQueueMode(mode)
}

func (s *Scheduler) SetAutoQueueMode(mode library.AutoQueueMode) {
	if _, ok := library.ParseAutoQueueMode(string(mode)); !ok {
		schedLog.Error().Str("mode", string(mode)).Msg("invalid scheduled auto-queue mode; disabling automatic queueing")
		mode = library.AutoQueueOff
	}
	s.mu.Lock()
	s.autoQueue = mode
	s.mu.Unlock()
	schedLog.Info().Str("mode", string(mode)).Msg("scheduled auto-queue mode set")
}

func (s *Scheduler) AutoQueueMode() library.AutoQueueMode {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.autoQueue
}

// SetSyncMode sets the mode used for scheduled syncs (quick or full).
func (s *Scheduler) SetSyncMode(mode string) {
	s.mu.Lock()
	switch mode {
	case "quick":
		s.syncMode = library.SyncModeQuick
	default:
		s.syncMode = library.SyncModeFull
	}
	resolved := s.syncMode
	s.mu.Unlock()
	schedLog.Info().Str("mode", string(resolved)).Msg("scheduled sync mode set")
}

// SetSyncSchedule configures the library sync cron schedule.
// Pass an empty string to disable.
func (s *Scheduler) SetSyncSchedule(schedule string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Remove previous entry if set
	if s.syncEntry != 0 {
		s.cron.Remove(s.syncEntry)
		s.syncEntry = 0
		schedLog.Info().Msg("removed previous sync schedule")
	}

	if schedule == "" {
		schedLog.Info().Msg("sync schedule disabled")
		return nil
	}

	id, err := s.cron.AddFunc(schedule, func() {
		s.runSync()
	})
	if err != nil {
		schedLog.Error().Err(err).Str("schedule", schedule).Msg("invalid cron expression")
		return err
	}

	s.syncEntry = id
	schedLog.Info().Str("schedule", schedule).Msg("sync schedule configured")
	return nil
}

func (s *Scheduler) runSync() {
	s.mu.Lock()
	mode := s.syncMode
	autoQueueMode := s.autoQueue
	s.mu.Unlock()

	schedLog.Info().Str("mode", string(mode)).Msg("scheduled sync starting")
	ctx := context.Background()
	autoQueueAllowed := autoQueueMode != library.AutoQueueOff
	if autoQueueAllowed {
		empty, err := s.dlMgr.LibraryIsEmpty(ctx)
		if err != nil {
			schedLog.Error().Err(err).Msg("cannot determine whether scheduled sync library is empty; skipping auto-queue")
			autoQueueAllowed = false
		} else if empty {
			schedLog.Warn().Str("auto_queue_mode", string(autoQueueMode)).Msg("scheduled sync started with an empty library; skipping auto-queue for this run")
			autoQueueAllowed = false
		}
	}

	var added int
	var err error
	switch mode {
	case library.SyncModeQuick:
		added, err = s.syncSvc.QuickSync(ctx)
	default:
		added, err = s.syncSvc.FullSync(ctx)
	}
	if err != nil {
		if errors.Is(err, library.ErrSyncInProgress) {
			schedLog.Info().Msg("sync already running, skipping scheduled run")
			return
		}
		schedLog.Error().Err(err).Str("mode", string(mode)).Msg("scheduled sync failed")
		return
	}
	schedLog.Info().Int("added", added).Str("mode", string(mode)).Msg("scheduled sync complete")

	if autoQueueAllowed {
		queued, err := s.dlMgr.QueueAfterSync(ctx, autoQueueMode, added)
		if err != nil {
			schedLog.Error().Err(err).Int("queued", queued).Str("auto_queue_mode", string(autoQueueMode)).
				Msg("failed to auto-queue books after sync")
			return
		}
		schedLog.Info().Int("queued", queued).Str("auto_queue_mode", string(autoQueueMode)).Msg("auto-queue after sync complete")
	}
}

// Start begins the cron scheduler.
func (s *Scheduler) Start() {
	schedLog.Info().Msg("starting scheduler")
	s.cron.Start()
}

// Stop gracefully stops the scheduler, waiting for running jobs.
func (s *Scheduler) Stop() {
	schedLog.Info().Msg("stopping scheduler")
	ctx := s.cron.Stop()
	<-ctx.Done()
	schedLog.Info().Msg("scheduler stopped")
}
