<!-- file: docs/plans/2026-12-side-records-to-core.md -->
<!-- guid: 0dbe8554-a779-4c85-957a-774395fb40a9 -->

# Moving per-run side records onto core's run storage

Status: **approved by the owner on 2026-12-19 (D1, D2 and D3: yes to all three).** Follow-up tasks are unblocked.
Written 2026-12-19 against `main` at f1b3716. TODO id `TASK-SIDE-RECORDS-TO-CORE`.
Follow-up tasks: [`docs/agent-tasks/finish-2026-12/TASK-08a` to `TASK-08j`](../agent-tasks/finish-2026-12/README.md).

## Summary

The tasks flip (F5-18) left three books key families holding records that belong to
a core run: `taskresult:<run>:<book>` (per-book results), `taskstate:<run>[:params]`
(job state and journals) and `tasksummary:<run>` (summaries). Reads fall back to the
retired HEAD families `op_result:`, `opstate:` and `opsummary:`. Every run ID used as a
key is the core `RunID` (`kinds_t7.go`, `plugins/dedup/env.go` and
`maintenance/jobs/kinds.go` all pass `string(rc.RunID())` down as the op ID), so each
record already names a core run.

The owner's 2026-12-09 target holds, with three changes found by reviewing it:

1. **Review decisions are not run records.** The review screen's apply and reject
   handlers rewrite a finished fetch run's result rows to `applied` / `rejected`.
   Core refuses row writes once a run is terminal (the closed-ledger rule on
   `ReplaceRows`), and that rule is right. So the per-book review decision moves to
   its own small books family, and the fetch result itself becomes an immutable core
   run row. (Decision D1.)
2. **Summaries are never read.** `GetOperationSummaryLog` and
   `ListOperationSummaryLogs` have no caller outside tests. They become the run's
   Result as planned, and the old rows are deleted, not converted. (Decision D3.)
3. **The metadata-upgrade cursor is not per-run.** `metabatch/upgrade.go` stores a
   sweep cursor under the fixed key `taskstate:metabatch:metadata-upgrade-cursor`. It
   outlives every run, so it moves to its own books key, not to a run checkpoint.

Writes go only through the running kind's `RC`, so core's attempt fencing covers them.
Reads from HTTP handlers go through a run-record reader on the tasks client.

## 1. Inventory

Store methods live in `internal/books/store/pebble_store_operations.go`. The
`internal/plugins/maintenance/deps_jobs.go` wrappers only forward. Line numbers drift.

### `taskresult:` (per-book results)

| File: function / site | Reads or writes | Kind |
| --- | --- | --- |
| `server/metadata_candidate_op.go` Run (seed tally, l.363) | reads own run | metadata candidate fetch |
| `server/metadata_candidate_op.go` per-book row (l.468) | writes own run | metadata candidate fetch |
| `server/metadata_ops.go` bulk fetch (l.220, 396, 445, 1021, 1179, 1228) | reads + writes own run | bulk metadata fetch (FetchAll / FetchForBookIDs) |
| `server/metadata_batch_candidates.go` l.862, 1010, 1439 (list fetches, review page) | reads other runs | HTTP: review screen |
| `server/metadata_batch_candidates.go` l.1219/1245, 1293/1320 (reject, mark) | reads + **rewrites a terminal run** | HTTP: review decisions |
| `server/apply_when_scanned_op.go` l.340, 572 | reads + **rewrites the fetch run** (`applied`) | apply-when-scanned |
| `server/bulk_apply_preview.go` l.332, 432, 556 | reads fetch run; writes own run (verdict rows, index row) | bulk apply preview |
| `server/maintenance_fixups.go` l.199 | reads other run | HTTP: fixup results |
| `maintenance/jobs/revert_metadata_fetch.go` l.165 | reads the fetch run | revert-metadata-fetch |
| `metabatch/candidates.go` l.278 (latest result per book over up to 5,000 fetch runs) | reads other runs | metabatch / OnlyUnmatched |
| `maintenance/jobs/scan_composer_tags.go` l.113, 186, 241 | reads + writes own run | scan-composer-tags |
| `maintenance/jobs/backfill_merge_undo_pointers.go` l.176 | writes own run | backfill-merge-undo-pointers |
| `maintenance/jobs/merge_chapter_groups.go` l.599 | writes own run | merge-chapter-groups |
| `maintenance/jobs/bulk_deluge_import.go` l.111 | writes own run | bulk-deluge-import |
| `server/books_t7_deps.go` l.400, 764 | forwarders | (gate wrappers) |
| `GetOperationResultsPage` | no non-test caller | dead |

### `taskstate:` (state and journals)

All per-run state goes through `internal/operations/state.go`
(`SaveCheckpoint` / `LoadCheckpoint` / `ClearState`) except the two direct users.

| File: function / site | Reads or writes | Kind |
| --- | --- | --- |
| `itunes/service/importer.go` l.363-739 | both | iTunes import |
| `dedup/write_gate_sites.go` l.119-125, `dedup/drain_stale.go` l.227 | both | dedup drain / apply |
| `organizer/service.go` l.391 | clear | organize |
| `server/metadata_ops.go` l.1501, 1537 | both | bulk write-back |
| `maintenance/jobs/recompute_book_aggregates.go` l.162-253 | both | recompute-book-aggregates |
| `maintenance/jobs/backfill_file_hashes.go` l.774-782, 1170 (chunk journal, direct) and l.1252-1439 (checkpoint) | both | backfill-file-hashes |
| `metabatch/upgrade.go` l.174, 198 (fixed key, not a run) | both | metadata-upgrade sweep |
| `maintenance/jobs/retention_and_hygiene.go` l.337-372 | deletes stale state | retention sweep |
| `books/writer/metafetchgate/store.go` l.248 | forwarder | (gate) |

Finding: the retention sweep scans only `opstate:`, the retired prefix. Nothing deletes
an orphaned `taskstate:` row today. Moving state into run checkpoints fixes this,
because core's `Delete` and `Prune` remove a run's checkpoints with the run.

### `tasksummary:` (summaries)

| File: function / site | Reads or writes | Kind |
| --- | --- | --- |
| `maintenance/jobs/backfill_book_files.go` l.195 | writes | backfill-book-files |
| `maintenance/jobs/recompute_book_aggregates.go` l.273 | writes | recompute-book-aggregates |
| `maintenance/jobs/backfill_file_hashes.go` l.1467 | writes | backfill-file-hashes |
| `GetOperationSummaryLog`, `ListOperationSummaryLogs` | no non-test caller | dead |

## 2. Core capacity

`core/tasks/stores.go` `RunStore` already has per-run **rows** (`ReplaceRows`, `Rows`,
`MarkRow`, `Marks`), named **checkpoints** (`SaveCheckpoint`, `Checkpoint`), a chunk
ledger (`SaveChunk`, `Chunks`), item outcomes (`PutItem`), and a terminal **Result**
(`RunRecord.Result`, returned by a kind's `Run`, bounded by `rc.ResultLimit()`).

| Use | Core feature | Gap (app-neutral, in core) |
| --- | --- | --- |
| Per-book result written as the run goes | `Row` | `Row` has no opaque payload (only string maps), and `ReplaceRows` replaces a whole prefix. Needs `Row.Data json.RawMessage` (size-bounded) and a one-row put through `RC`, refused once terminal. **G1** |
| Reading another run's rows from an HTTP handler | `RunStore.Rows` | No read surface on the tasks client for an app. Needs a run-record reader (rows, one row, a named checkpoint) checked by the run's View rule. **G2** |
| "Latest result per book" across all fetch runs | none | Without an index this reads every row of up to 5,000 runs. Needs rows-by-subject (rows carry `Subjects` already). **G3**, sized by TASK-08a |
| Job state and resume | `rc.Checkpoint` / `rc.Restore` | `RC` exposes only the unnamed checkpoint, and the executor uses names of its own. Needs named variants (`rc.CheckpointAs(name, v)`, `rc.RestoreAs`) over the existing `attempt.Checkpoint(name, v)`. **G4** |
| backfill-file-hashes chunk journal | named checkpoint (G4) | none beyond G4 |
| Summary | `Run` returns `R` | none |
| Review decision on a finished run | none, on purpose | stays in books (D1) |

Every gap is additive. `RunStore` is frozen by the API-stability gate, so G1 to G3 land
as optional capability interfaces found by type assertion, like `KindCounter`.
`NativeStores` implements them, and `taskstest/storesuite.go` gets a case for each.
`make -C core coredoc` must be re-run and committed.

## 3. Migration

Recommended: **convert, then retire** (D2). Ageing out does not work. Review history
has no expiry, and the families would keep needing dual reads indefinitely.

One new books data step at the next books level (after `BooksIntegrationsLevel` = 4;
check `flipshape/stepids.go` for the current top). It raises the store level, so it
needs a prod-copy rehearsal before release. It works in chunks with a persisted cursor,
like M4:

- `taskresult:` and `op_result:` rows → core rows of the same run through
  `tasks.Importer.RunData{Rows: …}`, the only path allowed to write rows into a terminal
  run. A row whose run no longer exists is deleted. A row whose status is
  `applied` / `rejected` also writes its decision into the review family (D1).
- `taskstate:` / `opstate:` of an open run → named checkpoint `books.state`
  (`:params` → `books.state.params`). Rows of a terminal or missing run are deleted.
  The metadata-upgrade cursor moves to its own key.
- `tasksummary:` / `opsummary:` → deleted (never read; D3).
- The three `taskresult:` / `taskstate:` / `tasksummary:` claims then refuse every Set,
  like the HEAD families did, and the fallback reads are removed.

Where M4's v1 history went is not clear from the code. The TODO says it is in
`head-v1-result:` checkpoints, but no code on `main` names that string. Spec 05-tasks
5T.8 says v1 history came in as terminal runs with log pages and that v1 checkpoints
were named `v1`. The store's fallback comment says M4 moved the `op_result:` rows into
core. If that is true, the review screen cannot see those results today, because it
reads only the books families. TASK-08a answers this on a prod copy. Whatever it finds,
the reader in TASK-08d reads it.

## 4. Order of PRs

Each step can ship alone and carries its own tests. ★ = store-level change.

| Step | Task | Model | Ships alone because |
| --- | --- | --- | --- |
| 0 | 08a prod-copy census, read-only | Claude | measures only |
| 1 | 08b core G1 + G2 + G4 | Opus | additive core API, unused by books yet |
| 2 | 08c review decisions in their own books family, overlaid on results by readers | Sonnet | works on today's `taskresult:` rows |
| 3 | 08d per-book results: write core rows via `RC`, read core → `taskresult:` → `op_result:` | Sonnet | dual read keeps old runs visible |
| 4 | 08e job state: `operations/state.go` and the hash journal on named checkpoints, read fallback | Sonnet | resume of a run started before deploy still finds its old row |
| 5 | 08f summaries become the run Result | Sonnet | nothing reads the old rows |
| 6 | 08g metadata-upgrade cursor on its own key, one-time fallback | Haiku | isolated |
| 7 | 08h core G3 rows-by-subject + switch the "latest per book" readers (only if 08a shows the scan is slow) | Opus | additive; old reader stays as fallback |
| 8 | 08i ★ convert-and-retire data step, remove fallbacks | Opus | gated by level and rehearsal |
| 9 | 08j prod-copy rehearsal of 08i, then release | Claude | — |

Steps 2, 5 and 6 can run beside step 1. Steps 3 and 4 need step 1. Step 8 needs steps
2 to 6.

## 5. Risks

- **Review screen history.** Results must stay visible across all steps. Steps 3 and 4
  only add a read source. Step 8 converts before it retires. The census (08a) and the
  rehearsal (08j) compare per-run row counts before and after.
- **Resume after restart (owner rule).** A run interrupted mid-deploy between steps 4
  and 8 holds its state in `taskstate:`. 08e's fallback read covers it, and 08i converts
  open runs' state into checkpoints. Writing through `RC` keeps attempt fencing, so a
  zombie attempt can't overwrite a newer one. Each of 08d and 08e adds a restart test:
  interrupt, deploy the new code, resume, and get no refetch and no lost book.
- **Read cost on ~10,000 books.** A fetch run's rows are one prefix scan (same as
  today). The risk is `metabatch/candidates.go`, which walks up to 5,000 fetch runs and
  every row of each. 08a times it on the prod copy. Over ~2 s, step 7 is required.
- **Row size.** Candidate JSON per book can be several KB. G1 bounds `Row.Data`, and
  08a records the largest `taskresult:` value so the bound fits real data.
- **Closed-ledger rule.** Any writer that turns out to write another run's rows is a
  review decision and goes to 08c's family, never into core rows.

## Owner decisions (approved 2026-12-19: yes to D1, D2 and D3)

- **D1** Review decisions (applied/rejected) in a books family keyed by run and book.
  Recommended. The alternative is letting core accept marks on terminal runs, which
  weakens the closed ledger for every app.
- **D2** Convert and retire (recommended) vs. leave the families to age out.
- **D3** Delete `tasksummary:` / `opsummary:` rows instead of converting them. They
  are never read. Recommended.

## Census (TASK-08a)

Measured 2026-12-19 by Claude on a **copy** of the production store taken from a ZFS
snapshot at 16:02Z (snapshot destroyed after the copy, copy deleted after the census),
opened read-only. Production was not touched.

### Item 1: the six families

| Family | Keys | Value bytes | Distinct runs | Largest value | Run with most rows |
| --- | --- | --- | --- | --- | --- |
| `taskresult:` | 39,609 | 130,915,643 | 50 | 8,888 B | `01M9YNRJ613J8FJ18DP6C9DBKT` (bulk-apply-preview, 2026-12-16): 13,371 rows |
| `taskstate:` | 1 | 92 | 0 (the one key is `taskstate:metabatch:metadata-upgrade-cursor`) | 92 B | — |
| `tasksummary:` | 1 | 495 | 1 | 495 B | `01M9DWEBPB3M08V22TAM700WY3` (backfill-file-hashes): 1 |
| `op_result:` | 0 | 0 | 0 | — | — |
| `opstate:` | 0 | 0 | 0 | — | — |
| `opsummary:` | 0 | 0 | 0 | — | — |

`taskresult:` rows by run kind: 40 `candidate-fetch` runs, 8 `bulk-apply-preview`, 2
`stale-refetch`. The oldest run is 2026-12-09. Every row has the same six JSON fields:
`id, operation_id, book_id, status, result_json, created_at`. The largest `stale-refetch`
run (`01MA3Z74THENKVFJB3Z8QWWX63`) has 8,259 rows, 34.7 MB.

### Item 2: those runs in core's run store

| Family | Runs | In core | Terminal | Open | Not in core |
| --- | --- | --- | --- | --- | --- |
| `taskresult:` | 50 | 50 | 50 (all `succeeded`) | 0 | 0 |
| `taskstate:` | 0 (1 key, not a run) | — | — | — | the cursor key |
| `tasksummary:` | 1 | 1 | 1 (`succeeded`) | 0 | 0 |
| `op_*` | 0 | — | — | — | — |

Core's run store holds 47,164 runs; 1 is not terminal (a `schedule`-triggered run).

### Item 3: where M4's imported v1 per-book results are

**`head-v1-result:` exists.** It is a checkpoint name in core's run store, one checkpoint
per book: `c/tasks/ckpt/<run>/head-v1-result:<book id>` (for composer-tag scans the
suffix is the **file path**, not a book id).

| | Keys | Value bytes | Runs |
| --- | --- | --- | --- |
| `head-v1-result:*` checkpoints, total | **2,527,381** | **4,060,450,002 (≈4.06 GB)** | **526** |

By run kind (all 526 runs are in core and terminal):

| Kind | State | Keys | Bytes | Runs |
| --- | --- | --- | --- | --- |
| books.retired.metadata-candidate-fetch | succeeded | 876,568 | 1,389,284,932 | 115 |
| books.metadata.candidate-fetch | succeeded | 397,870 | 850,957,096 | 292 |
| books.metadata.candidate-fetch | timed_out | 88,386 | 235,708,660 | 3 |
| books.metadata.candidate-fetch | interrupted_dropped | 14,369 | 23,311,886 | 1 |
| books.metadata.candidate-fetch | canceled | 5,048 | 6,005,516 | 3 |
| books.maintenance.scan-composer-tags | succeeded | 465,477 (path-named) | 376,032,762 | 1 |
| books.retired.composer-tag-scan | succeeded / failed | 230,538 / 148,285 (path-named) | 180,463,152 / 122,412,034 | 2 / 1 |
| books.metadata.bulk-apply-preview | succeeded | 134,003 | 760,839,958 | 92 |
| books.retired.missing-file-repair | succeeded | 75,174 | 54,308,216 | 8 |
| books.retired.maintenance.repair-missing-files | succeeded | 71,876 | 54,830,844 | 1 |
| books.retired.bulk-metadata-fetch | failed | 19,731 | 6,264,258 | 5 |
| books.maintenance.backfill-merge-undo-pointers | succeeded | 56 | 30,688 | 2 |

Largest single `head-v1-result:` value: 1,097,034 B (run `01M2HFCNTWDACMPDWF1BK1K38H`).

All checkpoint names in `c/tasks/ckpt/` (count, bytes): `head-v1-result:*` 2,527,381 /
4.06 GB; `head-run-extras` 31,679 / 4.0 MB; `head-v1-summary` 7,496 / 2.9 MB; `v1` 1,041 /
9.0 MB; `head-v2-state` 503 / 5.9 MB; `head-v1-type` 414; `core.rc` 91; `core.zero` 15;
`head-v1-operation` 6; `core.approved` 2. Total 2,568,628 checkpoint keys (4.08 GB).

Core **rows** (`c/tasks/row/`): 46 runs, 343 MB, all `books.repairs.*` kinds (row ids
`plan/…`, `plan:…`, and fragment-consolidation's class prefixes). No per-book v1 results
live in rows.

**Can the review screen see them today? No.** No code on `main` names `head-v1-result`
(or any `head-v1-*` / `head-run-extras` checkpoint). The review screen and every other
reader of per-book results read only `taskresult:`, with `op_result:` as fallback, and
`op_result:` is empty. So the candidate results of 414 candidate-fetch runs (299 core
`candidate-fetch` + 115 retired v1 fetch runs; ≈1.38 M values) are stored but invisible.
TASK-08d's reader has to read these checkpoints, and TASK-08i must decide what to do with
the 4 GB of them. 844,056 of these checkpoint **names** embed absolute file paths.

### Item 4: timing `CandidateFetchOps` plus the per-run `GetOperationResults` loop

Opened the copy read-only through core storage (books owner with the flip's level step,
plus core's level owner), built the books store over its legacy range, and timed the real
functions (`metabatch.CandidateFetchOps(store, 5000)`, then `GetOperationResults` per run,
and `metabatch.LatestMatchedBookIDs`), 3 repetitions, 4 CPUs:

| Rep | CandidateFetchOps | Runs found | Results loop | LatestMatchedBookIDs |
| --- | --- | --- | --- | --- |
| 0 | 3.8 ms | **0** | 0.2 µs | 86 µs (0 books) |
| 1 | 79 µs | 0 | 0.1 µs | 74 µs |
| 2 | 69 µs | 0 | 0.1 µs | 91 µs |

**It is fast because it finds nothing, and that is very likely a bug.**
`CandidateFetchOps` lists runs through `ListOperationsV2Since`, which reads the books
families `opv2:op:` / `opv2:open:` / `opv2:done:`. On the prod copy every `opv2:` key and
every `operation:` key is gone (M4 moved them into core). So on production data:

- `LatestMatchedBookIDs` returns an empty set, so `OnlyUnmatched` excludes nothing
  (`internal/server/metadata_ops.go:651`, `internal/server/metadata_batch_candidates.go:146`).
- Every other `CandidateFetchOps` caller (the Resume Review picker, the active-fetch dedup
  guard, latest results per book) sees no fetch runs.

Limit of the test: the books store was opened bare over the copy, without the served boot
wiring. By code, every non-mock implementation of `ListOperationsV2Since` on `main` ends at
`PebbleStore.ListOperationsV2Since` (`internal/books/store/pebble_store_ops_v2.go:994`,
`opv2:` keys only); the two maintenance adapters (`internal/plugins/maintenance/kinds_t6_g3.go:453`,
`deps_t6g3.go:219`) only delegate to it. No implementation reads core runs, so the served
app should see the same 0.

Raw cost of the work a correct version would do, same copy (read-only scan, wall time
including the Pebble open and ~3 s WAL replay): all `taskresult:` rows (39,609, 131 MB)
**3.7–3.8 s**; all core checkpoints (2,568,628 keys, 4.08 GB) **34.6 s**. A "latest result
per book" over `taskresult:` for 40 fetch runs would cost about 1 s or less; one that also
reads the `head-v1-result:` checkpoints of 414 fetch runs (≈1.38 M values, ≈2.5 GB) would be
far over 2 s. **On that basis TASK-08h (rows by subject) is needed** if the v1 results are
to count.

**TASK-08h as built (2026-12-20).** Adversarial review of the design changed three
things. (1) The index key carries no task kind, because `Importer.RenameKind` would have
to move every entry; the reader filters by kind from the run record instead. (2) An index
that only covers rows written after it deployed cannot answer "latest per book" on its
own, and a mix of indexed and unindexed runs would silently drop books. So the reader
answers only once a `subjix` mark exists, and only `RebuildSubjectIndex` writes it;
until then books scans as before. (3) Because an older build writes rows without index
entries, the rebuild must run only inside 18i's level step. 18i also has to move the
`taskresult:` rows and the `head-v1-result:` checkpoints into core rows first, or the
index would miss them. Benchmark (10,000 books, 20 runs, in-memory store): index
220 ms, reading every run's rows 397 ms; the scan grows with the number of runs and
rows (about 1.4 M imported values on prod), the index with the number of books. These two numbers are estimates from a raw scan, not a timed run of the fixed
listing.

### Item 5: `taskresult:` rows with status `applied` or `rejected`

**0.** Status counts over all 39,609 rows: `matched` 13,852; `blocked` 15,468; `skipped`
6,737; `no_match` 1,908; `apply` 1,636; `index` 8 (`apply` / `blocked` / `skipped` /
`index` are bulk-apply-preview verdict rows). No review decision is stored as a
`taskresult:` status today, so TASK-08c has nothing to move from this family. Not checked:
whether decisions live in another family.

## TASK-08i as built (2026-12-20)

One cutover data step, `books.side-records-cutover`, raises the books level to 5
(`flipshape.BooksSideRecordsLevel`) after the level-5 versioned step; the level-5 spec
retires `taskresult:`, `taskstate:` and `tasksummary:`, so every Set on them is refused
afterwards. Code: `internal/books/sidecutover`.

- **Keyed part (shards, resumable).** Each source row is converted or dropped in the same
  batch that deletes it. `taskresult:` → a core row of its run (`RunData{Rows}`, class =
  status, subject = the book); a row core already holds is kept as core has it; a run
  that is gone → deleted; a key/value mismatch, a bad value or a value over 64 KiB is
  quarantined. `applied`/`rejected` also writes the review decision (set-if-absent).
  `taskstate:<run>` / `:params` of an open run → checkpoints `books.state` /
  `books.state.params`; of a terminal or missing run → deleted; the legacy upgrade
  cursor moves to `metaupgrade:cursor` unless that key is already set. `tasksummary:` →
  deleted (D3). `op_result:`/`opstate:`/`opsummary:` were already retired and drained by
  M4 (0 rows on prod, census item 1).
- **Finish (new `datamigrate.DataMigration.Finish` hook).** Runs once after the last
  shard, before Verify, on a real run only, and must be idempotent. It converts every
  run's `head-v1-result:` checkpoints (runs in parallel, each run in bounded batches that
  delete what they convert), then calls `RebuildSubjectIndex` **last**, which writes the
  `subjix` mark. A crash anywhere resumes at verifying and reruns Finish.
- **v1 rules.** A value converts when it decodes, has a book id and names its own run;
  otherwise it is dropped and counted (`invalid`). The first value per book in key order
  wins (`core_kept` for the rest). **Values over core's 64 KiB row limit are dropped,
  logged and counted (`oversize`).** The census saw a largest value of 1,097,034 B, so
  18j's rehearsal must report the oversize count before release.
- **Fallbacks removed.** `runrecords` reads core rows only (no `taskresult:`, no
  `head-v1-result:`), `operations/state.go` uses only the named checkpoints, the
  metadata-upgrade cursor reads only its own key, and retention no longer sweeps
  `opstate:`. The five legacy store methods stay until iTunes removal (19a) lands;
  todo `SIDE-RECORDS-STORE-METHODS`.
- **Tests.** `internal/books/sidecutover/step_test.go`: answers over a seeded R1 store,
  a crash matrix (a crash clone after every importer write, reboot, same answers and
  index), and dry-run counts equal real counts. An r2corpus case is left as todo
  `SIDE-RECORDS-CORPUS-CASE` (needs the R0 corpus writer); 18j's prod-copy rehearsal
  covers real data.
- **Known gap.** A fresh install records the step done without Finish, so it has no
  `subjix` mark and readers scan (todo `SUBJIX-FRESH-INSTALL`).

## TASK-08j rehearsal (2026-12-20)

Both rehearsals ran on a ZFS clone of the prod store on the rehearsal host, in containers with no network. Prod was not touched. Previous binary: v0.235.52-1-gf742e047d (store levels books=4, core=1).

### Rehearsal 1: FAIL (main 20b840e2e, tree b731fe88)

The data step was exactly right: counts matched the census prediction and the dry run. Two code defects blocked release:

- **Start deadline.**
  - Finish extended the start timeout once, at its start, and never reported progress.
  - Finish plus the subject index rebuild took about 19 minutes, while the deadline after the single extension was 636.6 s.
  - Under prod's systemd the start would have been killed partway through Finish.
  - Fixed by #5519: `startprogress.Report` per committed v1 page and during `RebuildSubjectIndex`.
- **Empty review screen.**
  - `runrecords.New` reads rows through `tasks.RunRecords`, which the kernel's `Deps.Tasks` forwarder (`*moduleTasks`) did not implement.
  - Every per-book result read therefore returned empty, with no error. After the boot, recent-fetches went from 10 to 0 runs and results from 7,890 to 0.
  - The same defect already hid every v1 run's results on the previous binary.
  - Fixed by #5523: the forwarder now passes Rows, Row, Checkpoint, Checkpoints and RowsBySubject through.
- Boot 2 was clean and the previous binary exited 78.

### Rehearsal 2: PASS (main 9b2f3a9b = v0.235.61, tree 6a04cb58c888fd5cb286c8619a70ad0baadd00eb)

| Check | Result |
|---|---|
| Census before boot | taskresult: 40,872 keys / 55 runs (08a: 39,609 / 50); taskstate: 1; tasksummary: 1; op_*: 0; head-v1-result: 2,527,381 keys / 526 runs (same as 08a); largest value 1,097,034 B stored |
| Dry run | exit 0; Finish counts equal to the census prediction |
| Keyed part | read 40,874, written 40,872 (all result-converted), quarantined 0; tasksummary dropped; legacy cursor superseded (metaupgrade:cursor already set) |
| Finish | runs=526 rows=2,527,210 core_kept=0 invalid=0 **oversize=171** decisions=483 |
| Start deadline | held: 7,287 extensions, largest gap 36.6 s (limit 300 s); ready about 18 min after start |
| Retired families | taskresult:, taskstate:, tasksummary:, op_result:, opstate:, opsummary: all 0 keys; 0 head-v1-result checkpoints left |
| Core rows | 262,732 → 2,830,814 (+40,872 +2,527,210); all 581 converted runs hold exactly the expected rows; other runs unchanged |
| Marks | metaupgrade:cursor set; subjix mark written; subject index 2,707,368 entries; candreview: 483 |
| Review screen API (previous vs new) | all 44 runs the previous binary showed are identical; 414 runs it hid now show results (459 visible, 1,390,134 results); 7,901 per-book statuses the same, 0 changed, 0 missing |
| Store level | books=5 |
| Boot 2 | clean, ready in 13.6 s, no step re-applied, deadline held |
| Previous binary | exit 78, level refusal logged, 0 store changes |
| Interrupted Finish | SIGKILL at 386 s, mid-Finish, on a second fresh clone. The reboot resumed with the 208 runs still holding checkpoints (1,120,143 rows + 92 oversize = the 1,120,235 keys left) and ended with the same counts and empty retired families. |

The 171 oversize values are dropped by design (core's 64 KiB row limit). Each is logged with its run and size.
