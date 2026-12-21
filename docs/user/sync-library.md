# Sync Your Library

Sync updates Audplexus metadata from Audible and refreshes library visibility.

## Sync Modes

### Quick Sync

Use when:

- you recently bought books
- you want a fast metadata refresh

### Full Sync

Use when:

- destination libraries are out of date
- metadata/path matching seems wrong
- you want a full refresh pass

## Run Sync Manually

1. Open Dashboard.
2. Start Quick or Full sync.
3. Watch phase progress.

![Dashboard sync quick run](./screenshots/sync-run-controls-quick-run.png)
![Dashboard sync full run](./screenshots/sync-run-controls-full-run.png)

## Phase Progress You Will See

- Audible Library
- File System Scan
- Library Scan
- Collection Sync

You may also see per-destination progress when more than one destination is configured.

If an Audible account fetch fails, the Audible sync fails without changing
the existing book inventory or account ownership. If Audible reports more
titles than it returns, Audplexus updates the returned titles but preserves
missing books and ownership until a complete sync.
Sync continues requesting pages until Audible returns an empty page, even if it
has already reached Audible's reported total. An empty page does not guarantee
that Audible exposed every owned title.

![Dashboard sync phase panel](./screenshots/sync-monitor-phase-panel-result.png)
![Dashboard sync destination subphase](./screenshots/sync-monitor-destination-progress-result.png)

## Scheduled Sync

Set in Settings:

- cron schedule
- mode (quick/full)
- automatic queue mode: off, newly discovered books only, or all eligible
  missing books (the previous backlog behavior)

If the Audplexus library is empty and automatic queueing is enabled, manual
Quick and Full Sync ask before they can queue the Audible library. Choosing to
skip affects only that sync. Scheduled and setup-triggered syncs are
noninteractive: they run without auto-queueing when the local library is empty,
and do not alter the saved mode.

Newly-discovered mode records first discoveries durably, including preorders.
A future Audible release date delays the download attempt; once the date passes,
Audplexus tries the download but does not treat the date as proof of
availability. Pending discoveries remain for later syncs if a sync is partial
or queue insertion fails. This mode does not queue older missing books merely
because they are already in Audplexus.

![Settings sync schedule edit](./screenshots/settings-config-sync-schedule-edit.png)
![Settings sync mode select](./screenshots/settings-config-sync-mode-select.png)
![Settings sync auto queue save](./screenshots/settings-config-sync-auto-queue-save.png)

## If Sync Says Already Running

Only one sync can run at a time. Wait for current run to finish, then retry.

