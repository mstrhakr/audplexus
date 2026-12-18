package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/mstrhakr/audplexus/internal/database"
	"github.com/mstrhakr/audplexus/internal/library"
)

const exclusionHoldDuration = 5 * time.Minute
const restoreQueueWorkers = 4
const restoreQueueTimeout = 30 * time.Second

var errInvalidExclusionSelection = errors.New("invalid book selection")

type exclusionSelection struct {
	IDs         []int64 `json:"ids"`
	AllMatching bool    `json:"all_matching"`
}

func libraryBookFilter(values url.Values) database.BookFilter {
	filter := database.BookFilter{
		Search:    values.Get("search"),
		SortBy:    values.Get("sort"),
		SortDir:   values.Get("dir"),
		AccountID: values.Get("account"),
	}
	if filter.SortBy == "" {
		filter.SortBy = "purchase_date"
	}
	if filter.SortDir == "" {
		filter.SortDir = "desc"
	}
	switch status := values.Get("status"); status {
	case "":
	case "available":
		filter.ExcludeStatuses = []database.BookStatus{database.BookStatusUnavailable}
	default:
		value := database.BookStatus(status)
		filter.Status = &value
	}
	switch values.Get("on_disk") {
	case "yes":
		value := true
		filter.OnDisk = &value
	case "no":
		value := false
		filter.OnDisk = &value
	}
	switch values.Get("excluded") {
	case "yes":
		value := true
		filter.ExcludeAutoDownload = &value
	case "no":
		value := false
		filter.ExcludeAutoDownload = &value
	}
	for key, vals := range values {
		if !strings.HasPrefix(key, "presence_") || len(vals) == 0 {
			continue
		}
		id := strings.TrimPrefix(key, "presence_")
		switch vals[0] {
		case "in":
			filter.PresentInDestinations = append(filter.PresentInDestinations, id)
		case "out":
			filter.MissingFromDestinations = append(filter.MissingFromDestinations, id)
		}
	}
	return filter
}

func (s *Server) exclusionSelectionIDs(c *gin.Context, selection exclusionSelection) ([]int64, error) {
	if !selection.AllMatching {
		if len(selection.IDs) == 0 {
			return nil, errInvalidExclusionSelection
		}
		seen := make(map[int64]bool, len(selection.IDs))
		for _, id := range selection.IDs {
			if id <= 0 || seen[id] {
				return nil, errInvalidExclusionSelection
			}
			seen[id] = true
		}
		return selection.IDs, nil
	}
	if len(selection.IDs) != 0 {
		return nil, errInvalidExclusionSelection
	}
	books, _, err := s.db.ListBooks(c.Request.Context(), libraryBookFilter(c.Request.URL.Query()))
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(books))
	for _, book := range books {
		ids = append(ids, book.ID)
	}
	if len(ids) == 0 {
		return nil, errInvalidExclusionSelection
	}
	return ids, nil
}

func (s *Server) handlePrepareDownloadExclusion(c *gin.Context) {
	var selection exclusionSelection
	if err := c.ShouldBindJSON(&selection); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid selection"})
		return
	}
	ids, err := s.exclusionSelectionIDs(c, selection)
	if err != nil {
		if errors.Is(err, errInvalidExclusionSelection) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "select at least one valid book"})
		} else {
			webLog.Error().Err(err).Msg("failed to select books for exclusion")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load matching books"})
		}
		return
	}
	token, err := uuid.NewRandom()
	if err != nil {
		webLog.Error().Err(err).Msg("failed to create exclusion hold token")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not prepare exclusion"})
		return
	}
	expires := time.Now().Add(exclusionHoldDuration)
	preview, err := s.db.PrepareDownloadExclusion(c.Request.Context(), ids, token.String(), expires)
	if err != nil {
		if errors.Is(err, database.ErrExclusionHoldUnavailable) {
			c.JSON(http.StatusConflict, gin.H{"error": "some books are already being edited or no longer exist"})
			return
		}
		webLog.Error().Err(err).Msg("failed to prepare download exclusion")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not prepare exclusion"})
		return
	}
	if s.downloads != nil {
		addActiveConversions(preview, ids, s.downloads.ActivePipelineItems())
	}
	c.JSON(http.StatusOK, gin.H{"token": token.String(), "expires_at": expires, "preview": preview})
}

func addActiveConversions(preview *database.ExclusionPreview, ids []int64, active []library.PipelineStateItem) {
	selected := make(map[int64]bool, len(ids))
	for _, id := range ids {
		selected[id] = true
	}
	for _, id := range preview.ActiveBookIDs {
		delete(selected, id)
	}
	for _, item := range active {
		if item.Stage != "converting" || !selected[item.BookID] {
			continue
		}
		title := item.Title
		if title == "" {
			title = item.ASIN
		}
		preview.Active = append(preview.Active, title)
		delete(selected, item.BookID)
	}
}

func (s *Server) handleFinishDownloadExclusion(c *gin.Context) {
	var input struct {
		Token         string `json:"token"`
		Apply         bool   `json:"apply"`
		RemoveWaiting bool   `json:"remove_waiting"`
	}
	if err := c.ShouldBindJSON(&input); err != nil || input.Token == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid exclusion confirmation"})
		return
	}
	removed, err := s.db.FinishDownloadExclusion(c.Request.Context(), input.Token, input.Apply, input.RemoveWaiting)
	if err != nil {
		if errors.Is(err, database.ErrExclusionHoldUnavailable) {
			c.JSON(http.StatusConflict, gin.H{"error": "confirmation expired; select the books again"})
			return
		}
		webLog.Error().Err(err).Msg("failed to complete download exclusion")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not complete exclusion"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"removed": removed})
}

func (s *Server) handleRestoreAutomaticDownloads(c *gin.Context) {
	var selection exclusionSelection
	if err := c.ShouldBindJSON(&selection); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid selection"})
		return
	}
	ids, err := s.exclusionSelectionIDs(c, selection)
	if err != nil {
		if errors.Is(err, errInvalidExclusionSelection) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "select at least one valid book"})
		} else {
			webLog.Error().Err(err).Msg("failed to select books for restoration")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load matching books"})
		}
		return
	}
	restored, err := s.db.RestoreAutomaticDownloads(c.Request.Context(), ids)
	if err != nil {
		if errors.Is(err, database.ErrExclusionHoldUnavailable) {
			c.JSON(http.StatusConflict, gin.H{"error": "some books are being edited; try again after the confirmation finishes"})
			return
		}
		webLog.Error().Err(err).Msg("failed to restore automatic downloads")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not restore automatic downloads"})
		return
	}
	queued, failed := 0, 0
	// Once inclusion commits, finish processing even if the client disconnects.
	queueCtx := context.WithoutCancel(c.Request.Context())
	autoQueueMode := library.AutoQueueOff
	if len(restored) > 0 {
		settingCtx, cancel := context.WithTimeout(queueCtx, restoreQueueTimeout)
		autoQueueMode, err = s.resolveAutoQueueMode(settingCtx)
		cancel()
		if err != nil {
			webLog.Error().Err(err).Msg("failed to load auto-queue mode for restored books")
			c.JSON(http.StatusInternalServerError, gin.H{
				"error":    "books were included, but auto-queue could not be checked; use Queue Missing if needed",
				"restored": len(restored),
			})
			return
		}
	}
	if autoQueueMode != library.AutoQueueOff {
		if s.downloads == nil {
			webLog.Error().Msg("download manager unavailable for restored books")
			failed = len(restored)
		} else {
			queued, failed = s.queueRestoredBooks(queueCtx, restored, autoQueueMode)
		}
	}
	if c.Request.Context().Err() != nil {
		webLog.Info().Int("restored", len(restored)).Int("queued", queued).Int("failed", failed).
			Msg("completed automatic queueing after restore client disconnected")
	}
	if failed > 0 {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":    "books were included, but some could not be queued; use Queue Missing to retry",
			"restored": len(restored), "queued": queued, "failed": failed,
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{"restored": len(restored), "queued": queued})
}

func (s *Server) queueRestoredBooks(ctx context.Context, ids []int64, mode library.AutoQueueMode) (int, int) {
	jobs := make(chan int64)
	var workers sync.WaitGroup
	var mu sync.Mutex
	queued, failed := 0, 0
	for range min(restoreQueueWorkers, len(ids)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for id := range jobs {
				bookCtx, cancel := context.WithTimeout(ctx, restoreQueueTimeout)
				var added bool
				var err error
				if mode == library.AutoQueueDiscovered {
					added, err = s.downloads.QueueDiscoveredBookByID(bookCtx, id)
				} else {
					added, err = s.downloads.QueueAutomaticBookByID(bookCtx, id, 0)
				}
				cancel()
				if err != nil {
					webLog.Error().Err(err).Int64("book_id", id).Msg("failed to queue restored book")
				}
				mu.Lock()
				if err != nil {
					failed++
				} else if added {
					queued++
				}
				mu.Unlock()
			}
		}()
	}
	for _, id := range ids {
		jobs <- id
	}
	close(jobs)
	workers.Wait()
	return queued, failed
}
