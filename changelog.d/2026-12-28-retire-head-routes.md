### Removed

#### The switched-off job routes

Deletes the 32 old job routes and their handlers: `/api/v3/ops/*`,
`/api/v1/operations/v2*`, `/api/v1/operations/{timeline,events,pause,resume}`,
`/api/v1/op-defs*`, `/api/v1/tasks*`, `/api/v1/maintenance-window/{run,status}` and
`/api/v1/system/logs`. Production has answered 404 on all of them since jobs moved to
the core task engine; the app uses `/api/core/v1/tasks/*` and
`/api/core/v1/system/logs`. Third step of
`docs/plans/2026-12-retire-head-job-system.md`.

Also deletes what only those routes used: the old registry's operator pause gate, its
start precondition, and the opaccess stream checks. The preview resolver is now a test
helper (`internal/testutil/previewtest`).

### Fixed

- Messages and "gone" answers that told people to call a deleted job route now name the
  core route that works.
