# Changelog

## [0.8.0]

### Added

- Add automatic queue modes for off, newly discovered books, or all eligible
  missing books. Existing users' legacy setting continues to select the
  missing-books mode.
- Track first discoveries durably, defer future-dated preorders until their
  release date, and retry pending discoveries after later syncs.
- Warn before an interactive sync can queue an empty library; noninteractive
  syncs still run without auto-queueing and leave the saved setting unchanged.
- Add per-book automatic-download exclusions and bulk selection, with
  confirmation holds that coordinate with queued work.
- Persist Audible API rate-limit cooldowns per account, honor usable
  `Retry-After` guidance, and preserve rate-limited downloads for retry.
- Announce the planned organization transfer and link to migration guidance.

### Improved

- Keep other Audible accounts and reorganization work available while one
  account is cooling down.
- Preserve existing books and ownership when Audible sync is incomplete.
- Clarify Queue Missing behavior and update the Audible SDK to v0.4.0.
