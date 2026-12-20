<!-- file: docs/agent-tasks/scan-side-by-side/README.md -->
<!-- guid: be78eb14-add6-4cf6-8f7f-bfb6326b3560 -->

# Let other jobs run beside the library scan

Owner's ask (2026-12-20): while the deep scan drains its backlog
(`books.library.scan-process`, one batch of up to 200 folders chaining the next),
other book-writing jobs such as the credits backfill and the bulk metadata apply
should run on the books the current batch is **not** processing. His sketch: the
scan marks what it is working on as claimed ("dirty"), and other jobs, which are
mostly more targeted, start on everything else.

Read this whole file before any task in this folder. Tasks: TASK-01 (core) first,
then TASK-02 (scan) and TASK-03/TASK-04 (one job each, in parallel), then TASK-05
(Claude only, prod check).

## How it works today

- Core's dispatcher (`core/internal/executor/dispatch.go`, `gate` and
  `overlapsSet`) defers a queued run whose write set overlaps any running run's.
  Overlap is `tasks.Overlaps`: same module and kind, and either ref is kind-wide
  (empty ID) or both IDs are equal.
- A kind can narrow its dispatch write set per run with `Common.Subjects`
  (`core/internal/executor/start.go`, `writeSet`). `Effects.Writes` stays the
  write fence.
- `scan-process` batches already narrow theirs (`internal/server/scan_process.go`,
  `processSubjects`): `books/scan_pending#<folder id>` for each folder plus
  `books/books#<id>` for every existing book that owns a file in those folders.
- The credits backfill (`books.maintenance.credits-backfill`), the bulk apply
  (`books.metadata.batch-apply-cached`) and most other whole-library jobs declare
  **kind-wide** writes (`books/books`, `books/authors`, ...). A kind-wide ref
  overlaps every ID ref, so any batch that touches one existing book blocks them,
  and while they run every such batch waits for them (hours).
- Core already has a per-item lock table (`core/internal/executor/budget.go`,
  `refTable`): `rc.LockRefs`, `ic.LockRefs` and `ItemSpec.ExclusiveRefs` all take
  it, all-or-wait, sorted. **No books kind uses it yet.**
- Already fixed (PR "fix(scan): queue chained scan batches at low priority",
  2026-12-20): a batch enqueued its successor at normal priority, so the
  successor always dispatched before any low-priority job waiting on the scan.
  Successors now queue at `PriorityLow`, so waiting jobs get a turn between
  batches. That is turn-taking, not running side by side; this folder is the
  side-by-side part.

## The design (owner's idea, fixed after adversarial review)

1. **Claims are ref locks, not a stored flag.** A run whose dispatch write set
   has ID refs (the scan batch's books) holds those refs in core's `refTable`
   for its whole run, taken at claim time. A stored "dirty" flag on book rows
   would survive crashes as a stuck claim, cost a write per book per batch, and
   still need every other job to read and honour it; the lock table already has
   the all-or-wait semantics and dies with the run.
2. **Opt-in "per-item" writes.** A kind may declare some of its kind-wide writes
   as *per-item*: it promises that every write to an entity of that kind happens
   inside an item (or `LockRefs` call) holding that entity's ID ref. At dispatch,
   a per-item kind-wide ref does **not** conflict with an ID ref, because the
   ID-holder's ref locks and the per-item run's item locks exclude each other at
   the row level. Everything else keeps today's rule. A kind that cannot keep
   the promise (dedup merges of arbitrary pairs, organize moving files, the full
   scan) simply doesn't opt in and stays exclusive.
3. **Items wait, they don't skip.** An item that needs a book the scan holds
   waits on the lock (a batch is minutes). Skipping would need a "come back
   later" list that survives restarts; waiting needs nothing. A wait that
   outlasts the item's own timeout fails that item the normal way, and the run's
   existing per-item failure reporting covers it.

## Holes found in the original sketch, and where each is closed

| # | Hole | Closed by |
| --- | --- | --- |
| H1 | The blocked jobs are not targeted: the credits backfill and bulk apply walk the whole library with kind-wide writes. "Start on what the scan isn't using" only works if they lock per book. | TASK-03, TASK-04 move them to per-book item locks and opt in |
| H2 | The scan's subjects are a guess made before it reads tags. Processing can attach a file to an existing book outside the subjects (ASIN or title match elsewhere in the library), or merge into one. Under today's rule that never mattered (kind-wide jobs were excluded); under the new rule it would be an unlocked write. | TASK-02: one choke point in the scan's book save that locks any book not already held before writing it |
| H3 | Shared rows. The scan and the credits backfill both find-or-create **authors** (and the scan, **series**) by name. Two runs at once can each create "Stephen King". Book locks don't cover this. | TASK-02 + TASK-03: find-or-create takes `books/authors#name:<normalized>` (and `books/series#name:<normalized>`) around the lookup and insert; `authors`/`series` become per-item only after both kinds do it |
| H4 | Deadlock. The scan locks books incrementally (subjects at claim, extras during the run). If an item held book B and then wanted A while the scan held A and wanted B, both hang. | Rule enforced in TASK-01 docs and TASK-03/04 code: a per-item kind takes **all** of an item's refs in one call and never nests. Then only the scan locks incrementally, and an item never waits while holding something the scan wants |
| H5 | The dispatcher can't block on a lock. Claiming a scan batch while a backfill item holds one of its books must not stall dispatch. | TASK-01: claim try-locks the ID subjects; on conflict the run is deferred with a new reason (`reflock`) and retried next pass |
| H6 | Stale snapshot. A whole-library job lists book IDs at start; the scan deletes or merges some of them mid-run. | TASK-03/04: "book not found" inside an item is a skip, counted in the result, not a failure |
| H7 | Subjects that error fall back to the kind's full write set silently (`dispatch.go`: `ws = c.d.writes`), which looks exactly like this bug. | TASK-01: log and count the fallback (`subjects_error` deferral detail) |
| H8 | Restarts. Ref locks are in memory. | Nothing to do: every run restarts through the resume sweep and re-claims; `scan_pending` ownership already survives restarts |
| H9 | The write fence. Narrowing dispatch must never widen what a Writer may touch. | `Effects.Writes` is unchanged; per-item is a dispatch-only marker |

## What the build found (2026-12-20)

- **H2 and H3 were already closed.** The scanner holds the per-book scan lock
  (`internal/scanlock`, `internal/scanner/scan_book_lock.go`) over every book
  row it reads and merges, version group and rows discovered mid-save included
  (`requireHeld` restarts the book with the wider set). Every single-book apply
  takes the same lock (owner rule 2026-09-30: a scan never blocks anything).
  Author, series and narrator create is resolve-or-create under the store's
  name-index lock (`MintAuthor`, `CreateSeries`, `CreateNarrator`). So TASK-02
  needs no code; a per-item job closes H2 by taking the scan lock of each book
  it writes, after its core ref locks (order: core refs, then scan lock; the
  scanner never waits on a core lock while it holds a scan lock).
- **Self-deadlock (new hole, fixed in #5526).** A run holding its subjects in
  the shared ref table would wait on itself the first time it locked one of
  them (a Fixer row, a write choke point). The run's own locks skip its subject
  hold.
- **Await stays strict.** `awaitSelfBlock` keeps the old overlap rule: a
  per-item child of a parent holding subjects would deadlock on them.
- **Only `books/books` matters for the scan.** A `scan-process` batch's
  dispatch set is `books#id` plus `scan_pending#id`, so a job's kind-wide
  `authors`, `book_files` and the rest never conflicted with it. Opting in
  `books/books` alone is enough, and the others stay exclusive against kinds
  that name them (the maintenance batch children name `book_files#id`).
- **Full scan and folder auto-scan already run beside everything.** Since
  #5396 they dispatch with `books/library_scan` only. The jobs here hold the
  scan stand-down (`books.library.scan`) for that reason; it does not cover
  `scan-process`.
- **Credits backfill is not ready to opt in** (TASK-03 lists why). The bulk
  apply (TASK-04) is done.

## Non-goals

- No change to which kinds stay exclusive beyond the two named jobs. Others can
  opt in later with the same pattern.
- No stored claim flag on book rows.
- No UI change. The run view already shows deferral reasons; TASK-01 adds
  `reflock`.
