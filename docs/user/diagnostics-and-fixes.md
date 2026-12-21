# Diagnostics and Fixes

Use this page when books are missing or destination indexing looks wrong.

## Quick Checks

1. Confirm destination is enabled.
2. Run Test Connection on destination.
3. Verify destination library ID/section ID.
4. Run Full sync.

![Diagnostics page open](./screenshots/diagnostics-open-main-page-view.png)

## Compare Diagnostics

Open Diagnostics to compare what Audplexus has vs what destination reports.

Use this to spot:

- missing item on server
- path mismatch
- metadata match miss

![Diagnostics compare run](./screenshots/diagnostics-compare-controls-run.png)
![Diagnostics compare result table](./screenshots/diagnostics-compare-results-table.png)

## Targeted Scan

When one book is missing:

1. Open Diagnostics.
2. Run targeted scan for ASIN.
3. Pick destination(s).

![Diagnostics targeted scan open](./screenshots/diagnostics-targeted-scan-form-open.png)
![Diagnostics targeted scan run](./screenshots/diagnostics-targeted-scan-controls-run.png)
![Diagnostics targeted scan result](./screenshots/diagnostics-targeted-scan-result-banner.png)

Use after changing path mapping, library IDs, or moving files.

## Audible Library Coverage Probe

On the Diagnostics page, use **Sync and probe** under **Audible library coverage probe**. This runs Quick Sync with the configured auto-queue mode, which can start downloads, then compares a 100-item first-page request with a traversal at 50 items per page. It reports sync status, book and ownership counts before and after, ownership changes, and coverage results. The probe continues past a positive reported total until an empty page or a safety limit. A reported total of zero may mean the field was absent; the SDK cannot distinguish these cases.

The coverage check makes read-only Audible library requests, but the preceding Quick Sync changes library records and can start downloads. The report does not list titles or ASINs. Reaching an empty page is not proof of complete ownership coverage. Preorder visibility and delayed/backdated additions are not tested by this snapshot.

Ownership counts include only existing books; orphaned ownership rows are counted separately. API-to-ownership differences are omitted if coverage is incomplete or an item lacks an ID.

Use **Copy result** to copy the probe output or error for troubleshooting.

## If A Destination Keeps Failing

1. Disable that destination temporarily.
2. Keep other destinations enabled.
3. Fix credentials/path/server issue.
4. Re-enable and test connection.

## If Downloads Fail

1. Check free space and write permissions for downloads/audiobooks paths.
2. Retry failed item.
3. If repeated timeout/stall, retry later and check network path to Audible CDN.

