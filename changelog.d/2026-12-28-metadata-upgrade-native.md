### Changed

- The metadata upgrade job is defined in its own package (`internal/books/metaupgrade`)
  instead of on top of the old job system, and `internal/scheduler` is gone. The job's
  name, schedule, permissions, time limit and behavior do not change.
