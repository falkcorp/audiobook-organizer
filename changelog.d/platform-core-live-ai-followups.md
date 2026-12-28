### Fixed

#### One damaged AI batch job no longer holds up the jobs after it

The batch poll stopped at the first job row it could not read, so later jobs
waited until that row was repaired. It now advances every readable job and reports
the damaged one.

#### `core.realtime.max_coalesce_keys` now takes effect

The setting was accepted but never read. A coalescing event subscription now holds
at most that many keys at once and delivers events for further keys immediately.

### Removed

#### The `persist` flag of an integration's hold policy

It never did anything: every hold is stored. Existing instances that carry it still
load. A client that sends it in `limits.holds` gets a validation error.
