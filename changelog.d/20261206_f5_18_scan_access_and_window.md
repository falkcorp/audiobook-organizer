### Fixed

- F5-18 tasks flip: the dedup scan, embed, LLM review, purge-stale, split-book
  scan, AcoustID scan, reset and fingerprint-rescan kinds, and the reconcile
  scan, start on the scan.trigger scopes their buttons asked for, so editors
  keep today's access instead of getting a 500.
- F5-18 tasks flip: a definition's start precondition runs before HEAD's
  enqueue is forwarded to core (the auth-off diagnostics export is refused 409
  again).
- F5-18 tasks flip: the maintenance-window run answers 403, not 500, when core
  refuses the start because the caller lacks a member's start requirement.
  `tasks.ErrNotPermitted` is now exported from the core SDK for that.
