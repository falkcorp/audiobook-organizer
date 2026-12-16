<!-- file: docs/agent-tasks/save-first-apply/TASK-02-two-phase-batch-apply.md -->
<!-- guid: 9e837ba4-3a8b-462b-b327-cf59ac9b9148 -->

# TASK-02: two-phase batch apply (save all, then write files) in ONE job

**Effort:** L · **Closes review findings:** 3, 4, 5

## Goal
`metadata.batch-apply-cached` with `write_back` on: phase 1 saves every gate-passing book to the
database without waiting on file I/O; phase 2 then does the apply's own file work for the books
phase 1 applied. Both phases run inside the same job, under the same scan stand-down hold.

## Current code (read first)
- `internal/server/batch_apply_op.go` `batchApplyCore`: `runOne` takes a file slot
  (`writeBackFileGate.acquire`, ~line 631) BEFORE `run.Apply`; the 3-minute per-item timeout
  defers books when the disk is busy; a second "deferred" pass retries them.
- `internal/server/batch_apply_one.go` `applyCachedCandidateForBookTimed`: rename preflight
  (`RenamePreflightWithOptions`), DB apply, then `FinishApplyFileWorkTimed(..., true, true, ...)`.
  With `writeBack=false` it only downloads the cover (`FinishApplyFileWorkTimed(..., false, false)`).
- Native kind `batchApplyNative` and HEAD def share `batchApplyCore`; checkpoint via
  `batchApplyCheckpointState` + `batchApplyOverlay`.

## Steps
1. Phase 1 (`runOne`): no file-slot acquire. Apply with the rename preflight still on when
   `p.WriteBack`, but file work limited to the cover download (the `writeBack=false` branch).
   Add a parameter rather than editing the 77 call sites of the Timed function: e.g.
   `applyCachedCandidateForBookPhased(..., preflightRename, fileWork bool)` and keep the old
   function as a wrapper.
2. Batch-wide rename reservation: expose the preview's target paths (`RenamePreview.Moves[].To`
   in `internal/metafetch/apply_preview.go`) through a new method (e.g.
   `RenamePreflightTargets`), and in phase 1 keep a mutex-guarded `map[targetPath]bookID`. If a
   book's target is already reserved by another book in this run, refuse it with
   `applySkipFileWorkWouldFail` before its DB write. Release on a failed/refused apply.
3. Collect applied ids (`write_back` only). Add `WriteBackOwed []string` to
   `batchApplyOpParams`; checkpoint it with the phase-1 remainder; overlay it on resume
   (`batchApplyOverlay`). Mind the existing comments about `omitempty` and overlay semantics.
4. Phase 2: `t7ForEach` over the owed ids, `Concurrency: writeBackWorkers()`, take the file slot
   per book, run `svc.FinishApplyFileWorkTimed(tagger.WithoutBackup(ctx), id, "", true, true,
   metafetch.Unattended, check, pt)` (cover already downloaded). Count failures as
   `writeFailed`; checkpoint the phase-2 remainder. A gate timeout leaves the book owed (it
   stays flagged by TASK-01 for the sweep) instead of failing the run.
5. Remove the gate-deferred machinery (`gateDeferred`, retry pass) once phase 1 no longer waits.
6. Progress label + summary: "saved N, not applied M, files written K, file write failed F".
   Keep the summary's "applied N of M (...)" shape: `web/src/utils/applyResult.ts` parses it.
7. Cancel: phase 2 is skipped on cancel; books saved but not written keep `needs_writeback`
   (TASK-01) for the sweep (TASK-04). Log that.

8. The review lane (PR #5395) re-reads its list when the apply op's poll settles, so with one
   job it only refreshes after phase 2. Report the end of phase 1 as a distinct progress
   message ("saved N of M; writing files for K") and, in TASK-03's toast and the lane, treat
   that message as "saved": refresh the list then, not at the end of the files. Don't split
   phase 2 into a separate job to get this: the scan must stay held across both phases.

## Acceptance
- Test: with write_back on and a fake service, every gate-passing book's DB apply happens before
  any file work; file work runs once per applied book; refused books get none.
- Test: two books planning the same target → the second is refused before its DB write.
- Test: resume with `WriteBackOwed` set and `BookIDs` empty runs only phase 2.
- Test: the scan stand-down hold is held across both phases (one hold, released at the end).
- Existing `batch_apply_*` tests pass (update the ones that asserted inline file work).

## File ownership
`internal/server/batch_apply_op.go`, `batch_apply_one.go`, `books_t7_deps.go` (batch-apply
writer only), `internal/metafetch/apply_preview.go`.
