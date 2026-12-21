### Added

- `internal/booklock`: one helper for jobs that run beside the library scan and
  each other. It locks a set of books atomically (core ref locks, then the
  per-book scan lock, sorted, all-or-wait) so two jobs can't both read and
  rewrite the same book.
- A guard test lists every job that still locks all books for its whole run
  (147 today) and fails when a new one is added without a reason. Task files
  for converting them: `docs/agent-tasks/every-job-beside-scan/`.
