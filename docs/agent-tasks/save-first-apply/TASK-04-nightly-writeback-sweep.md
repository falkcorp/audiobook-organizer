<!-- file: docs/agent-tasks/save-first-apply/TASK-04-nightly-writeback-sweep.md -->
<!-- guid: f2915681-e9cc-4633-bbf7-a3c4161e23c6 -->

# TASK-04: nightly write-back sweep

**Effort:** M · **Depends on:** TASK-01 merged

## Goal
A scheduled job, nightly, that writes the files of every book flagged `needs_writeback`
(TASK-01), with the same file code the apply uses.

## Steps
1. New kind (HEAD def + native kind, like `library.bulk-write-back` in
   `internal/server/library_writeback_op.go`), e.g. `library.write-back-pending`:
   lists flagged books (a store scan; don't load whole books twice), holds the scan stand-down,
   runs `FinishApplyFileWorkTimed(ctx, id, "", true, true, metafetch.Unattended, check, pt)` per
   book under `writeBackFileGate`, `Concurrency: writeBackWorkers()`, checkpoints the remaining
   ids, resumes after restart. Rename follows the library setting (`metafetch.RenameFor`).
2. Schedule: add it to `schedulerDefaults()` in `internal/books/config.go` with
   `nightly("<name>", tasks.ScheduleConfig{Enabled: true})`. That needs an entry in
   `configkeys` HeadMaintenanceOrder, the config registry, and the schedule parity oracle
   (`internal/books/schedule_parity_test.go`, `boot_schedules_test.go`): follow how
   `library_organize` is wired end to end.
3. Cap per night (setting, default e.g. 2,000 books) so one bad night can't run for hours;
   leftovers stay flagged for the next night.
4. Books that fail every night (protected path with no library copy, a blocked rename) must not
   be retried forever silently: log them once per run with the reason, and count them in the
   summary.

## Acceptance
- Test: flagged books are written and unflagged; unflagged books untouched; cap respected;
  resume after a checkpoint skips done books.
- Schedule parity and boot-schedule tests pass.
