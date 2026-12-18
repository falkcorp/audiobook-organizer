<!-- file: docs/agent-tasks/finish-2026-12/TASK-02-bulk-apply-writeback-failures.md -->
<!-- guid: 39d400f3-68cf-42d6-9369-33556f4951ae -->

# TASK-02: bulk apply saves metadata but some books' file tags are not written

**Model:** Sonnet (Part B) · **Priority:** P1 · **Effort:** S-M · **Topic:** `bulk-apply-writeback-failures`

Start with the shared start block in [README.md](README.md).

## Problem

Two bulk applies (`batch-apply-cached`) on 2026-12-17 between 02:03 and 03:33 UTC logged
**10 "write-back failed"** books between them: the database change landed, the audio
files' tags did not. Nobody captured the error text. Production then ran a build from
before the two-phase batch apply (#5425 era; the two-phase change merged later as
`feat(metadata): save batch changes before writing audiobook files`), so some causes may
already be gone.

## Part A (the owner or Claude does this, not you): get the reasons

Each failure is a WARN line in the run's own log, written in
`internal/server/batch_apply_op.go`:

```text
write-back failed: <book label> — applied to database but writing the files failed: <error>
```

Open each of the two runs on the Activity page and copy those lines (book id and error)
into a new section at the bottom of this file, **with paths and host names replaced by
placeholders** (`/library/...`). This repo is public. If those runs are gone, run one
bulk apply of about 50 books on the current build and collect the same lines.

**Do not start Part B until Part A's lines are in this file.** If Part A shows zero
failures on the current build, check this task off in `HANDOFF.md` with that note.

## Part B (you): fix each cause

1. Group the collected errors by cause. For each group, find where the error comes from:
   start at `FinishApplyFileWorkTimed` in `internal/metafetch/service_files.go` and
   follow the tag-write and rename paths. Expected kinds (verify, don't assume):
   - a protected path (iTunes or read-only library folder) with no library copy;
   - a blocked rename (target occupied) that also stops the tag write;
   - a file missing or moved since the scan;
   - a tag-writer tool error (unsupported container, ffmpeg or taglib failure);
   - a timeout (`PerItemTimeout` is 3 minutes in `batch_apply_op.go`).
2. For each cause decide, and write the decision in the PR description:
   - **Our bug** (for example a blocked rename should not prevent the tag write): fix it
     and add a regression test in the same package.
   - **Expected** (protected path, file gone): the book must keep its "needs write-back"
     marker so the nightly write-back sweep retries it, and the log line must say the
     cause in plain words. Check that the marker is kept: the flag is
     `MetadataUpdatedAt` later than `LastWrittenAt` (see
     `docs/agent-tasks/save-first-apply/TASK-01-writeback-flag.md`).
3. The run summary already counts "write-back failed N". Add a per-cause breakdown to the
   run result (a `map[string]int`, like `organize_outcomes` in
   `internal/server/scan_process.go`) so the next failure says why without log digging.
   Keep the existing summary text unchanged: a parser reads it
   (`web/src/utils/applyResult.ts`).

## Do not edit

- `core/` anything.
- The certainty gate or the candidate pinning code (`internal/metafetch/apply_preview.go`).

## Tests

- `go test ./internal/metafetch/ ./internal/server/ -run 'Apply|WriteBack|Writeback' -race`
- `make web-test` if you touch `applyResult.ts` (you should not need to).
- `go test ./internal/arch/...`

## Done when

- Every cause from Part A is fixed or documented as expected, with the marker kept.
- The run result carries the per-cause counts. `changelog.d/` fragment. Row checked off.

## Part A results

_(to be filled in by the owner or Claude)_
