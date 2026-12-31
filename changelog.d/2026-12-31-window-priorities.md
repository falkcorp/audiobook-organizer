### Added

- Every job in the nightly maintenance window has a priority from 1 to 100, set
  under System > Maintenance. The window picks its next job each time one ends, so
  a change counts the same night. By default the missing-files check goes first,
  then quick cleanups, then reports, and the checksum fill-in last. A job that
  keeps missing its turn moves up a little each night.
- A job can be started for the night: `POST /api/core/v1/tasks/definitions/{kind}/runs`
  and the approval of a plan take `"window": "nightly"`. The job is stored now,
  waits in the queue, survives a restart and goes before the regular jobs.

### Changed

- The maintenance window runs two jobs at once (`core.tasks.windows.nightly.parallel`).
  Jobs that write the same things still wait for each other.
