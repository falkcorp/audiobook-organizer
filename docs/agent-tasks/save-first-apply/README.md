<!-- file: docs/agent-tasks/save-first-apply/README.md -->
<!-- guid: d24d2bd4-6b84-4888-808a-82b093408b1e -->

# Save-first bulk apply, write-back flag + nightly sweep, apply result toast

Owner decision (2026-12-16, card "Build it plus a nightly sweep"): a bulk metadata apply saves
every book to the database first, and only then writes the files (tags, renames). Books whose
files lag behind the database carry a real "needs write-back" flag, and a nightly job writes
them back as a safety net. The owner also wants a toast that says what an Apply did.

Already done on main (PR #5399): the bell shows "applied N/M" plus refusal reasons for
`metadata.batch-apply-cached` (`web/src/utils/applyResult.ts`, shell
`OperationsIndicatorFrame` `resultOf`). Reuse `parseApplyResult`/`describeApplyResult`.

## Order

| # | Task | Depends on | Parallel with |
|---|------|------------|---------------|
| 1 | [TASK-01 write-back flag](TASK-01-writeback-flag.md) | none | 3 |
| 2 | [TASK-02 two-phase batch apply](TASK-02-two-phase-batch-apply.md) | none (uses 01's flag if merged) | 3 |
| 3 | [TASK-03 apply result toast](TASK-03-apply-result-toast.md) | none | 1, 2 |
| 4 | [TASK-04 nightly write-back sweep](TASK-04-nightly-writeback-sweep.md) | 01 | none |
| 5 | [TASK-05 owner pick replaces a junk main author](TASK-05-owner-pick-replaces-junk-author.md) | none | 1, 3 |

TASK-01 and TASK-02 both touch `internal/metafetch`, but different files (see each task's
file ownership). Don't run 02 and 04 at the same time: both touch `internal/server/metadata_ops.go` neighbours.

## Rules for every task (from CLAUDE.md, enforced)

- Work in a worktree off `origin/main`; never edit main.
- File headers: `file:` + `guid:` only (no version line). Fragments in `changelog.d/` and
  `todo.d/` have NO header.
- Add a `changelog.d/` fragment. Conventional commits.
- Whole-library loops use a bounded worker pool (`registry.RunItems` / `t7ForEach` with an
  explicit `Concurrency`).
- Every job must survive a restart (checkpoint or idempotent re-run).
- Run `go build ./...`, `go vet` on touched packages, and the tests named in the task.
  `npm ci` in web/ may fail on main's lockfile (`@typescript/native`); then rely on CI.
- Open the PR as a draft, note which "Acceptance" lines you verified and how.

## Background: adversarial review findings (2026-12-16)

These are the holes the plan had. Each task says which one it closes.

1. `Book.MetadataUpdatedAt` is never written by production code, so the
   `needs_writeback` filter (`internal/audiobooks/service_filtering.go:506`) is always "no".
2. `SetLastWrittenAt` (`internal/books/store/pebble_store_itunes.go:14`) uses `ModifyBook`,
   which stamps `UpdatedAt = now`; it is skipped when 0 files were written
   (`internal/metafetch/service_writeback.go:~1107`), so a book whose tags already matched
   stays "dirty" forever.
3. `runBulkWriteBack` (`internal/server/metadata_ops.go:1282`) is NOT the apply's file work
   (`FinishApplyFileWorkTimed`): it skips protected (iTunes/import/Deluge) books instead of
   using their library copy, skips `policy:no-writeback`, records no rename outcome in the
   ledger, and a blocked rename kills the tag write. Don't use it for the apply's file phase.
4. A library scan running between the DB save and the file write can read the OLD tags and
   overwrite narrator/language/publisher/ASIN (`scanner.go` `applyScannerFields`), and
   queue identity proposals to revert title/author. The scan must stay held off from the first
   DB save until the last file write.
5. Deferring renames lets two books in one batch plan the same target path; the second rename
   then fails after its DB save (the 2026-09-13 incident shape). Targets must be reserved
   batch-wide before any save.
