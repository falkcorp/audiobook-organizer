<!-- file: docs/agent-tasks/restore-points/TASK-04-failure-restore-offer.md -->
<!-- guid: 522dd8f3-3474-46c5-9e68-dc8fb105e565 -->

# TASK-04: "massive failure" keeps the point and offers a restore

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Topic:** `restore-points-offer`
**Depends on:** TASK-02 and TASK-03 merged.

## Build

1. A run counts as a **big failure** when failed >= max(10, 20% of items attempted), or it
   errors out after writing anything. Then `Handle.End(true)` pins the point for 7 days
   and the run result gets `restore_offer: {point, taken_at, reason}`. Make the threshold
   config keys (`restore_points.fail_min`, `restore_points.fail_ratio`) with those defaults.
2. A restore-preview route next to the operation revert route (`RevertOperation` in
   `internal/server/handlers/operations/handler.go`; match its path style), e.g.
   `GET .../operations/:id/restore-preview`: the point, the other runs that wrote after
   it (from the operations store, by time and journal seq), and whether this run moved or
   rewrote files (it has file `OperationChange` rows).
3. A restore route beside it, e.g. `POST .../operations/:id/restore` (admin), body `{confirm: "<run id>"}`:
   1. If the run moved or rewrote files, run its operation revert first
      (`RevertOperation`, `internal/server/operation_revert_on_core.go`). If any file
      revert fails, stop and return the failures; **do not** restore the DB.
   2. Then `StageRestoreFromPoint` and request the restart.
4. The bell/notification for a big-failure run says a restore is available.
5. Adversarial cases to test: a second run started after the point (preview lists it);
   a run whose point was swept (offer disappears, route 410); a restore requested twice.

## Tests

Threshold edges; pin on failure, release on success; preview lists later runs; file-revert
failure blocks the DB restore; happy path stages and requests a restart (fake restarter).

## Done when

Tests pass, `changelog.d/` fragment, row checked off in `HANDOFF.md`. This qualifies for an
executive summary (`docs/process/executive-summaries.md`): add it in this PR.
