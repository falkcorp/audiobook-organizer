<!-- file: docs/agent-tasks/scan-side-by-side/TASK-04-bulk-apply-per-book.md -->
<!-- guid: 7e073e43-5b00-4b07-bc13-3749215598e5 -->

# TASK-04 — Bulk metadata apply locks per book and runs beside the scan

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Depends on:** TASK-01 and TASK-02 merged; parallel with TASK-03

## ⛔ START HERE

```bash
REPO=/path/to/audiobook-organizer
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/scan-side-apply" -b agent/scan-side-apply origin/main
cd "$REPO/.worktrees/scan-side-apply"
```

Read [README.md](README.md) first (holes H1, H3, H4, H6).

## Goal

`books.metadata.batch-apply-cached` (`internal/server/batch_apply_op.go`,
`batchApplyNative`) runs while scan batches drain, waiting only on the books a
batch holds.

> **Done 2026-12-20.** Each book's apply and its write-back run as items with
> `ExclusiveRefs` = the book and its version group (`applyBookLockSet`), then
> the scan lock of the same set inside the item (`underScanLock`). The native
> kind declares `PerItem(books/books)` only. A book the scanner holds past the
> item timeout is counted ("held by the library scan") and left for the next
> run. The metadata stand-down stays: it quiesces the full scan and folder
> scans (key `books.library.scan`), not `scan-process`, so it does not stop the
> two running together. The library copy an apply of a protected book writes
> is covered when it is in the book's version group, which it is by
> construction.

## Steps

Same pattern as TASK-03:

1. Each book's apply is one item holding `books#<id>` plus the author/series name
   refs it may create (TASK-02's helpers), all in one call, no nesting. Check
   the write-back and rename steps: if the apply renames or moves files, those
   file writes are part of the same item.
2. Book gone = skip, counted.
3. The apply kinds take a metadata stand-down today (`t7HeadMetadataStandDown` in
   `internal/server/kinds_t7.go`). Check whether that stand-down quiesces the
   scan; if it does, the two still can't run together, so say what you changed
   (or why it must stay) in the PR body.
4. Declare `Effects.PerItem` only for kind-wide refs that every write now covers.
5. Tests as in TASK-03, plus: a vanished book doesn't fail the run.

## Done when

`make ci` green, PR merged, HANDOFF row 26d checked.
