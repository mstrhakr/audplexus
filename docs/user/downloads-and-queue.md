# Queue and Download Books

Use this page to manage processing from queue to finished media.

## Queue Books

From Library or Dashboard:

- Queue single book
- **Queue Missing** queues all eligible missing books
- A book already queued or processing is skipped rather than queued twice.

## Automatic Queue Modes

Settings offers three mutually exclusive modes:

- **Off**: sync never queues books automatically.
- **Newly discovered books only**: queue a title only when Audible sync first
  adds it to Audplexus. Previously known missing books are not backlog. Excluded
  titles stay pending until included; manual individual downloads still work.
- **All eligible missing books**: preserve the previous behavior by queueing
  the eligible missing backlog when a sync finds books. This also includes
  previously known titles.

On upgrade, the old `sync_auto_queue_new` preference maps to **All eligible
missing books** when enabled and **Off** when disabled, until a mode is saved.
The `sync.auto_queue_new` config option is retained as a legacy alias; an
explicit `sync.auto_queue_mode` takes precedence when no saved preference
exists.

In newly-discovered mode, first discoveries are stored durably. A future Audible
release date delays queueing; after that date Audplexus attempts the download,
but the date alone does not prove the title is available. If sync or queue
insertion fails, pending discoveries remain for a later successful sync. If
Audible still cannot provide a queued title, its failed job remains visible in
Pipeline history.
Use **Retry Failed** when a download job has failed.

When a Quick or Full Sync starts with an empty Audplexus library and auto-queue
is enabled, the interactive UI asks whether to skip auto-queue for this run or
continue with the configured mode. Canceling leaves sync unstarted. Scheduled,
setup-triggered, and other noninteractive syncs still run but skip auto-queue
for that run; the saved preference is unchanged.

To leave books in your library without automatically downloading them, select
them in the Library and choose **Exclude from auto-download**. Select the page
checkbox to select the current page; you can then select all matching books
across pages. Use the automatic-download filter to find excluded books and
**Include in auto-download** to restore them.
Individual include/exclude buttons remain available while a book is queued or
being processed. When the current auto-queue setting is enabled, including
previously excluded eligible books queues those books immediately. It does not
queue other unselected or already-included books. Large selections continue
queueing if the browser disconnects, as long as the server keeps running. If
the server stops or queueing fails, use **Queue Missing** to retry eligible books.

Excluding books pauses their waiting download jobs for up to five minutes while
you choose whether to remove or keep those jobs. Jobs and conversions already active continue;
cancel them manually if needed. If the confirmation is abandoned, waiting jobs
resume after the hold expires. Exclusion does not stop Audible sync or prevent
an individually requested download. **Queue Missing** skips excluded books.
Automatic requests made during confirmation wait for the decision: they resume
if you cancel or the hold expires, and are discarded if you confirm exclusion.
An individual manual download remains allowed.

![Library queue single action](./screenshots/library-queue-book-actions-queue.png)
![Dashboard queue controls, including Queue Missing](./screenshots/downloads-queue-controls-queue-all-new.png)

## Pipeline Stages

Each book moves through:

1. Downloading
2. Decrypting
3. Processing/Organizing
4. Destination fan-out (for enabled destinations)

![Downloads pipeline stage view](./screenshots/downloads-monitor-pipeline-stages-result.png)

Example using synthetic book data. Stage labels and colored card edges distinguish active work; each card shows its own progress and available actions.

Mobile layout:

![Pipeline cards with wrapped titles and controls on mobile](./screenshots/downloads-monitor-pipeline-mobile-result.png)

## Dashboard Completions

The dashboard defaults to the last seven days and lists the ten newest
completions in that window. Choose 24 hours, seven days, 30 days, or all time.
The matching total includes entries beyond the ten shown; **View history** opens
the full Pipeline history for the selected window.

Older entries leave the dashboard as they age out of the selected window, but
remain in download history. Automatic dashboard refreshes preserve your selection.

## Pause, Resume, Cancel, Retry

Available actions:

- Pause downloads
- Resume downloads
- Cancel queued/active items
- Retry failed items

### Audible rate limits

If Audible returns a rate limit for a signed API request, the affected account
pauses its Audible requests and its downloads remain queued. Other accounts
and reorganization jobs can continue. Pipeline shows the account and its
cooldown deadline; pending downloads can still be cancelled.

Audplexus honors usable `Retry-After` guidance, or uses jittered backoff when
guidance is missing, invalid, or already elapsed. Repeated rate limits continue
to retry with a bounded fallback delay. Cooldowns persist across restarts.
A sync interrupted by a rate limit is reported as partial and is not retried
automatically; the next scheduled or manual sync can try again. A partial
Audible response does not remove existing library books or ownership.

If cooldown state cannot be read or saved, requests for that account are
blocked and Pipeline reports the problem. Check the logs and database, then
restart Audplexus once the problem is resolved. A cooldown that could not be
saved cannot be guaranteed to survive a restart.
This coordination is for a single Audplexus instance, not multiple instances
sharing a database. Authentication, token refresh, and CDN responses are not
classified as signed API rate limits.

![Downloads pause action](./screenshots/downloads-manage-controls-pause.png)
![Downloads resume action](./screenshots/downloads-manage-controls-resume.png)
![Downloads cancel action](./screenshots/downloads-manage-item-cancel.png)
![Downloads retry failed action](./screenshots/downloads-manage-item-retry.png)

## Reorganize and Redownload

- Reorganize: re-run organization for existing media.
- Redownload: fetch source again for a specific ASIN when needed.

![Downloads redownload action](./screenshots/downloads-manage-item-redownload.png)

## Common Expectations

- A finished raw download is not final completion; decrypt/process still run.
- If one destination fails, other destinations can still complete.
- Progress is visible in Downloads and Dashboard panels.
