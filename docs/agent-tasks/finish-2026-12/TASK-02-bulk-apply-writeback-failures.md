<!-- file: docs/agent-tasks/finish-2026-12/TASK-02-bulk-apply-writeback-failures.md -->
<!-- guid: 39d400f3-68cf-42d6-9369-33556f4951ae -->

# TASK-02: bulk apply saves metadata but some books' file tags are not written

**Model:** Sonnet (Part B) · **Priority:** P1 · **Effort:** S-M · **Topic:** `bulk-apply-writeback-failures`

Start with the shared start block in [README.md](README.md).

## Problem

Two bulk applies (`batch-apply-cached`) on 2026-12-18 between 03:25 and 03:33 UTC logged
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

**Part A is done (2026-12-19): see "Part A results" at the bottom. All 10 failures had one cause, a retired book.** If Part A shows zero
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

Gathered 2026-12-19 by Claude, read-only, from the production journal. Paths, host
names and user names are scrubbed.

**The window above is a day off.** The two `batch-apply-cached` runs ran on
**2026-12-18 03:25–03:33 UTC** (the evening of 2026-12-17 local time). There is no batch
apply between 2026-12-17 02:00 and 03:40 UTC.

| Run id | Created (UTC) | Finished (UTC) | Books asked | Applied | of which write-back failed | Not applied |
| --- | --- | --- | --- | --- | --- | --- |
| `01MA3JYEEH7G2Q273RH7G9WGP8` | 2026-12-18 03:25:48 | 03:30:50 | 92 | 24 | 6 | 68 |
| `01MA3JYGQF340QX2HF2Y82M00Q` | 2026-12-18 03:25:51 | 03:33:16 | 38 | 16 | 4 | 22 |

Both runs: trigger manual, state `succeeded`, stored Result `{}` (empty). Build running:
**v0.235.15** (`0dc138587b75`). It was replaced by v0.235.18 at 03:57Z.

All **10** lines (there were no paths in them):

| Run | Book id | Label | Error |
| --- | --- | --- | --- |
| …8P | `01KNDCD5SZATX6F53W31GD9YTY` | The Witcher - 0.6 - Sword of Destiny | book is retired |
| …8P | `01KZR7YPPQMEH11JJHRY4CSTEG` | Discworld 34 - Thud! by Terry Pratchett (Full Audiobook) | book is retired |
| …8P | `01KNDBZ1FJW51GRJA0GCMN4R14` | Darlington Romances 1 | book is retired |
| …8P | `01KNDBAA5ER58M0D2AJC1F1F66` | read by James T. Callum (Pyresouls Apocalypse) | book is retired |
| …8P | `01KZRAMX8V63RQBW0T0MB9W3PP` | 01 of 91 | book is retired |
| …8P | `01M2SYYD6ZMMD66A59N68C29CH` | Reason to Fear_copy1 (Craig A. Falconer) | book is retired |
| …2Q | `01KZRBKGC95414HFYE70X49QYF` | Book 5 | book is retired |
| …2Q | `01M4B7HS4Q8B5YF02F52QM8BGC` | Last Day of the Human | book is retired |
| …2Q | `01M4AEKCT79CA86DEZ90TP5C8K` | Chasmfall | book is retired |
| …2Q | `01M0V47FHKHZ84KMKPBS6YGM49` | read by narrator | book is retired |

Full error text, identical in shape on all ten:

```text
write-back failed: "<label>" — applied to database but writing the files failed:
apply file I/O: pipeline for book <id>: apply pipeline: book <id> is retired
(trashed or merged away), so none of its files were written: metadata: book is retired
```

**Grouped by cause: one cause, 10 of 10: the book was retired (trashed or merged
away).** None of the expected kinds listed in Part B (protected path, blocked rename,
missing file, tag tool, timeout) occurred.

What this means for Part B (observation, verify in code): the database half of the apply
landed on a **retired** book row and only the file half refused. Fix: the apply should
refuse a retired book **before** the database write and report it as a skip ("book is
retired"), not as a write-back failure; and a retired book must not keep a "needs
write-back" marker for the nightly sweep to retry forever. Not determined: whether these
books were already retired when the owner picked them, or were retired by a merge between
the pick and the apply. Handle both.

The other 90 WARN lines of the two runs are `not applied` gate refusals: 74
`identity_stale`, 10 `transcription_mismatch`, 3 `owner_manual_only`, 1 each
`partial_book`, `sequence_mismatch`, `sequence_missing_on_candidate`. 40 applies logged
"owner-reviewed apply: certainty gate overridden".
