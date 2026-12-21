package web

import (
	"context"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/mstrhakr/audplexus/internal/database"
	"github.com/mstrhakr/audplexus/internal/library"
)

type coverageSnapshot struct {
	BooksTotal     int   `json:"books_total"`
	Accounts       []int `json:"ownership_counts"`
	OrphanedOwners []int `json:"orphaned_ownership_counts"`
	ids            []map[string]struct{}
}

type coverageOwnershipChange struct {
	AccountNumber int  `json:"account_number"`
	Added         int  `json:"added"`
	Removed       int  `json:"removed"`
	APINotOwned   *int `json:"api_not_owned,omitempty"`
	OwnedNotAPI   *int `json:"owned_not_api,omitempty"`
}

func (s *Server) coverageSnapshot(ctx context.Context, accounts []library.EnabledAccount) (coverageSnapshot, error) {
	snapshot := coverageSnapshot{Accounts: make([]int, 0, len(accounts)), OrphanedOwners: make([]int, 0, len(accounts)), ids: make([]map[string]struct{}, 0, len(accounts))}
	books, total, err := s.db.ListBooks(ctx, database.BookFilter{})
	if err != nil {
		return snapshot, err
	}
	if len(books) != total {
		return snapshot, fmt.Errorf("library changed during snapshot")
	}
	snapshot.BooksTotal = total
	bookIDs := make(map[string]struct{}, len(books))
	for _, book := range books {
		bookIDs[book.ASIN] = struct{}{}
	}
	for _, account := range accounts {
		asins, err := s.db.ListASINsForAccount(ctx, account.ID)
		if err != nil {
			return snapshot, err
		}
		ids := make(map[string]struct{}, len(asins))
		orphaned := 0
		for _, asin := range asins {
			if _, ok := bookIDs[asin]; ok {
				ids[asin] = struct{}{}
			} else {
				orphaned++
			}
		}
		snapshot.Accounts = append(snapshot.Accounts, len(ids))
		snapshot.OrphanedOwners = append(snapshot.OrphanedOwners, orphaned)
		snapshot.ids = append(snapshot.ids, ids)
	}
	return snapshot, nil
}

func countCoverageDifference(a, b map[string]struct{}) int {
	n := 0
	for id := range a {
		if _, ok := b[id]; !ok {
			n++
		}
	}
	return n
}

func (s *Server) handleAudibleLibraryCoverageSync(c *gin.Context) {
	if s.sync == nil || s.accounts == nil || s.db == nil || s.downloads == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Sync diagnostics are unavailable."})
		return
	}
	if !s.audibleAuthenticated() {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Sign in to Audible before running this diagnostic."})
		return
	}
	if !s.sync.BeginLibraryCoverageProbe() {
		c.JSON(http.StatusConflict, gin.H{"error": "A sync or library coverage probe is already running."})
		return
	}
	defer s.sync.EndLibraryCoverageProbe()

	accounts := s.accounts.EnabledAccounts()
	mode, err := s.resolveAutoQueueMode(c.Request.Context())
	if err != nil {
		webLog.Error().Err(err).Msg("coverage diagnostic: failed to resolve auto-queue mode")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not check auto-queue settings."})
		return
	}
	before, err := s.coverageSnapshot(c.Request.Context(), accounts)
	if err != nil {
		webLog.Error().Err(err).Msg("coverage diagnostic: failed to capture pre-sync snapshot")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not capture pre-sync library counts; sync was not started."})
		return
	}

	added, syncErr := s.sync.QuickSyncForLibraryCoverageProbe(context.Background())
	progress := s.sync.GetProgress()
	syncResult := gin.H{
		"status": progress.Status, "books_found": progress.BooksFound,
		"books_added": progress.BooksAdded, "auto_queue_mode": mode,
		"queue_status": "skipped_sync_error",
	}
	if syncErr != nil {
		webLog.Error().Err(syncErr).Msg("coverage diagnostic: quick sync failed")
		syncResult["error"] = "Quick Sync failed; check application logs."
	} else {
		if progress.Status != "complete" {
			syncResult["error"] = "Quick Sync finished with errors; check application logs."
		}
		queued, queueErr := s.downloads.QueueAfterSync(context.Background(), mode, added)
		syncResult["queued"] = queued
		syncResult["queue_status"] = "complete"
		if mode == library.AutoQueueOff {
			syncResult["queue_status"] = "disabled"
		}
		if queueErr != nil {
			webLog.Error().Err(queueErr).Msg("coverage diagnostic: auto-queue failed")
			syncResult["queue_status"] = "failed"
			syncResult["queue_error"] = "Auto-queue failed; check application logs."
		}
	}

	report := gin.H{"sync": syncResult, "before": before}
	after, err := s.coverageSnapshot(c.Request.Context(), accounts)
	if err != nil {
		webLog.Error().Err(err).Msg("coverage diagnostic: failed to capture post-sync snapshot")
		report["snapshot_error"] = "Could not capture post-sync library counts."
	} else {
		report["after"] = after
	}
	coverage := runAudibleLibraryCoverage(c.Request.Context(), accounts)
	report["coverage"] = coverage
	if err == nil {
		changes := make([]coverageOwnershipChange, 0, len(accounts))
		for i, result := range coverage.Accounts {
			change := coverageOwnershipChange{
				AccountNumber: i + 1,
				Added:         countCoverageDifference(after.ids[i], before.ids[i]),
				Removed:       countCoverageDifference(before.ids[i], after.ids[i]),
			}
			if result.FullFetchComplete && result.Error == "" && result.ItemsWithoutID == 0 {
				missing := countCoverageDifference(result.ids, after.ids[i])
				extra := countCoverageDifference(after.ids[i], result.ids)
				change.APINotOwned, change.OwnedNotAPI = &missing, &extra
			}
			changes = append(changes, change)
		}
		report["ownership_changes"] = changes
	}
	c.JSON(http.StatusOK, report)
}
