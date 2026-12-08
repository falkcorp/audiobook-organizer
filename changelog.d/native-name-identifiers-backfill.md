### Added

- `books.maintenance.name-identifiers-backfill`: a native task kind for the
  name-identifiers backfill, so the job keeps running after the tasks flip
  retires the HEAD op. A preview counts what it would write; a live run needs
  `book_ids` and re-runs from the start after a restart (it is idempotent).
