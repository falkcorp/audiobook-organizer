### Removed

- **Nothing in the app reads the old job records any more.** The activity page,
  job results, diagnostics, reconcile, the dashboard, system status and the
  maintenance jobs read core's runs only. The records store itself goes in a
  later change.
- The Activity page's **Clear Stale** button and its route
  (`POST /api/v1/operations/clear-stale`). It repaired old job records, and no
  job has written one since jobs moved to core.

### Fixed

- The report cleanup no longer deletes the report files of a job that is still
  running: it looked for running jobs in the old records and never found one.
