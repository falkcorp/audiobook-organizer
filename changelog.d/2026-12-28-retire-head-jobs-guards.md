### Removed

#### Unused parts of the old job system

Deletes `pkg/ops/opstest` and `internal/operations/freshness`, which nothing
imported. First step of `docs/plans/2026-12-retire-head-job-system.md`.

### Added

#### Guards for removing the old job system

Shrink-only lists hold the files that still import HEAD's job packages or call
`EnqueueOp`; `native_common.golden` pins every native job's declaration; and
`testdata/head_schedule` freezes what HEAD's scheduler did in each parity
scenario, so the later removals can be checked against them.
