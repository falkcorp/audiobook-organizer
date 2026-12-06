### Added

- F5-18 step 5: core's task routes are served at `/api/core/v1/tasks`
  (definitions, runs, rows, items, logs, cancel, approve, decide, counts,
  timeline, schedules, pause) on any boot with core identity and the tasks
  switch on. Describe and `core/openapi/core.json` carry them, and the
  generated `@mediacore/api-client` has them.
