package web

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mstrhakr/audplexus/internal/library"
	audible "github.com/mstrhakr/go-audible"
)

const (
	audibleCoveragePageSize       = 50
	audibleCoverageSamplePageSize = 100
	audibleCoverageMaxPages       = 2000
	audibleCoverageTargetTitle    = "we are legion (we are bob)"
)

type audibleCoveragePageSizeResult struct {
	Requested     int `json:"requested"`
	Returned      int `json:"returned"`
	ReportedTotal int `json:"reported_total"`
}

type audibleLibraryCoverageResult struct {
	AccountNumber           int                           `json:"account_number"`
	Error                   string                        `json:"error,omitempty"`
	PageSizeProbe           audibleCoveragePageSizeResult `json:"page_size_probe"`
	FullPageSize            int                           `json:"full_page_size"`
	FullPagesFetched        int                           `json:"full_pages_fetched"`
	APIRequests             int                           `json:"api_requests"`
	FullItemsReturned       int                           `json:"full_items_returned"`
	UniqueIDs               int                           `json:"unique_ids"`
	DuplicateItems          int                           `json:"duplicate_items"`
	ItemsWithoutID          int                           `json:"items_without_id"`
	ReportedTotal           int                           `json:"reported_total"`
	TotalChangedDuringFetch bool                          `json:"total_changed_during_fetch"`
	ReportedTotalUndercount bool                          `json:"reported_total_undercount"`
	FullFetchComplete       bool                          `json:"full_fetch_complete"`
	CompletionReason        string                        `json:"completion_reason,omitempty"`
	TargetFound             bool                          `json:"target_found"`
	TargetPage              int                           `json:"target_page,omitempty"`
	TargetOnFirstPage       bool                          `json:"target_on_first_page"`
	TargetOnSamplePage      bool                          `json:"target_on_sample_page"`
	TargetPurchaseDate      string                        `json:"target_purchase_date,omitempty"`
	PurchaseDateOutOfOrder  int                           `json:"purchase_date_out_of_order"`
	PurchaseDateMissing     int                           `json:"purchase_date_missing"`
	PurchaseDateUnparseable int                           `json:"purchase_date_unparseable"`
	ids                     map[string]struct{}
}

type audibleLibraryCoverageReport struct {
	PreordersTested        bool                           `json:"preorders_tested"`
	DelayedAdditionsTested bool                           `json:"delayed_additions_tested"`
	Accounts               []audibleLibraryCoverageResult `json:"accounts"`
}

type audibleLibraryPageFetcher func(context.Context, int, int) (*audible.Library, error)

func probeAudibleLibraryCoverage(ctx context.Context, client *audible.Client) (audibleLibraryCoverageResult, error) {
	groups := append([]string(nil), audible.DefaultResponseGroups...)
	groups = append(groups, "relationships")
	fetchPage := func(ctx context.Context, page, pageSize int) (*audible.Library, error) {
		return client.GetLibrary(ctx,
			audible.WithPage(page),
			audible.WithPageSize(pageSize),
			audible.WithSortBy("-PurchaseDate"),
			audible.WithResponseGroups(groups...),
		)
	}
	return probeAudibleLibraryCoveragePages(ctx, fetchPage)
}

func (s *Server) handleAudibleLibraryCoverageProbe(c *gin.Context) {
	if s.sync != nil && !s.sync.BeginLibraryCoverageProbe() {
		c.JSON(http.StatusConflict, gin.H{"error": "A sync or library coverage probe is already running."})
		return
	}
	if s.sync != nil {
		defer s.sync.EndLibraryCoverageProbe()
	}

	if s.accounts == nil {
		c.JSON(http.StatusOK, audibleLibraryCoverageReport{Accounts: []audibleLibraryCoverageResult{}})
		return
	}
	c.JSON(http.StatusOK, runAudibleLibraryCoverage(c.Request.Context(), s.accounts.EnabledAccounts()))
}

func runAudibleLibraryCoverage(ctx context.Context, accounts []library.EnabledAccount) audibleLibraryCoverageReport {
	report := audibleLibraryCoverageReport{Accounts: []audibleLibraryCoverageResult{}}
	for i, account := range accounts {
		result := audibleLibraryCoverageResult{AccountNumber: i + 1}
		if account.Client == nil || !account.Client.IsAuthenticated() {
			result.Error = "not authenticated"
			report.Accounts = append(report.Accounts, result)
			continue
		}

		probeCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
		probe, err := probeAudibleLibraryCoverage(probeCtx, account.Client)
		cancel()
		if err != nil {
			webLog.Warn().Err(err).Int("account_number", i+1).Msg("audible coverage probe failed")
			result.Error = "Audible request failed; check the app logs."
		} else {
			result = probe
			result.AccountNumber = i + 1
		}
		report.Accounts = append(report.Accounts, result)
	}
	return report
}

func probeAudibleLibraryCoveragePages(ctx context.Context, fetchPage audibleLibraryPageFetcher) (audibleLibraryCoverageResult, error) {
	result := audibleLibraryCoverageResult{
		FullPageSize: audibleCoveragePageSize,
		PageSizeProbe: audibleCoveragePageSizeResult{
			Requested: audibleCoverageSamplePageSize,
		},
	}
	sample, err := fetchPage(ctx, 1, audibleCoverageSamplePageSize)
	if err != nil {
		return result, fmt.Errorf("request larger first page: %w", err)
	}
	if sample == nil {
		return result, fmt.Errorf("request larger first page returned no response")
	}
	result.PageSizeProbe.Returned = len(sample.Items)
	result.PageSizeProbe.ReportedTotal = sample.TotalResults
	result.APIRequests++
	result.TargetOnSamplePage = containsAudibleCoverageTarget(sample.Items)

	firstPage, err := fetchPage(ctx, 1, audibleCoveragePageSize)
	if err != nil {
		return result, fmt.Errorf("request first standard page: %w", err)
	}
	if firstPage == nil {
		return result, fmt.Errorf("request first standard page returned no response")
	}
	result.APIRequests++
	if sample.TotalResults > 0 && firstPage.TotalResults > 0 && sample.TotalResults != firstPage.TotalResults {
		result.TotalChangedDuringFetch = true
	}

	seen := make(map[string]struct{})
	result.ids = seen
	var previousPurchaseDate string
	noNewItemPages := 0
	for page := 1; page <= audibleCoverageMaxPages; page++ {
		response := firstPage
		if page > 1 {
			response, err = fetchPage(ctx, page, audibleCoveragePageSize)
			if err != nil {
				return result, fmt.Errorf("request library page %d: %w", page, err)
			}
			result.APIRequests++
		}
		if response == nil {
			return result, fmt.Errorf("request library page %d returned no response", page)
		}
		result.FullPagesFetched++
		result.FullItemsReturned += len(response.Items)
		if response.TotalResults > 0 {
			if result.ReportedTotal > 0 && result.ReportedTotal != response.TotalResults {
				result.TotalChangedDuringFetch = true
			}
			result.ReportedTotal = response.TotalResults
		}

		if len(response.Items) == 0 {
			result.FullFetchComplete = result.ReportedTotal == 0 || result.UniqueIDs >= result.ReportedTotal
			if !result.FullFetchComplete {
				result.CompletionReason = "empty_page_before_reported_total"
			} else {
				result.CompletionReason = "empty_page"
			}
			return result, nil
		}

		newIDs := 0
		for _, book := range response.Items {
			id := book.BestID()
			if id == "" {
				result.ItemsWithoutID++
			} else if _, exists := seen[id]; exists {
				result.DuplicateItems++
			} else {
				seen[id] = struct{}{}
				newIDs++
			}

			if isAudibleCoverageTarget(book) {
				if !result.TargetFound {
					result.TargetPage = page
					result.TargetPurchaseDate = book.PurchaseDate
				}
				result.TargetFound = true
				if page == 1 {
					result.TargetOnFirstPage = true
				}
			}

			if strings.TrimSpace(book.PurchaseDate) == "" {
				result.PurchaseDateMissing++
				continue
			}
			purchaseDate, parseErr := audible.ParseDate(book.PurchaseDate)
			if parseErr != nil {
				result.PurchaseDateUnparseable++
				continue
			}
			if previousPurchaseDate != "" {
				previous, _ := audible.ParseDate(previousPurchaseDate)
				if previous.Before(purchaseDate) {
					result.PurchaseDateOutOfOrder++
				}
			}
			previousPurchaseDate = book.PurchaseDate
		}
		result.UniqueIDs = len(seen)

		if result.ReportedTotal > 0 && result.UniqueIDs > result.ReportedTotal {
			result.ReportedTotalUndercount = true
		}

		if newIDs == 0 {
			noNewItemPages++
			if noNewItemPages >= 2 {
				result.CompletionReason = "two_pages_without_new_ids"
				return result, nil
			}
		} else {
			noNewItemPages = 0
		}
	}

	result.CompletionReason = "page_limit_reached"
	return result, nil
}

func containsAudibleCoverageTarget(books []audible.Book) bool {
	for _, book := range books {
		if isAudibleCoverageTarget(book) {
			return true
		}
	}
	return false
}

func isAudibleCoverageTarget(book audible.Book) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(book.Title)), audibleCoverageTargetTitle)
}
