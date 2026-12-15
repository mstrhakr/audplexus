package web

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/mstrhakr/audplexus/internal/database"
)

const exclusionHoldDuration = 5 * time.Minute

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
	c.JSON(http.StatusOK, gin.H{"token": token.String(), "expires_at": expires, "preview": preview})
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
	if err := s.db.RestoreAutomaticDownloads(c.Request.Context(), ids); err != nil {
		webLog.Error().Err(err).Msg("failed to restore automatic downloads")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not restore automatic downloads"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"restored": len(ids)})
}
