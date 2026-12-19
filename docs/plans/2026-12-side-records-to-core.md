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
