<!-- file: docs/agent-tasks/every-job-beside-scan/TASK-04-library-metadata-other.md -->
<!-- guid: f65d55c3-b02c-4a68-9f21-0b9a6cb63660 -->

# TASK-04: Library, metadata and the remaining kinds lock per book

**Model:** Opus · **Priority:** P2 · **Depends on:** README read

Mostly `internal/server/*_op.go`. The bulk apply (`batch_apply_op.go`,
`bookRefs`/`applyBookLockSet`) is the worked example. The metafetch
backfills already narrow each run with `Subjects` (reason
"narrows by Subjects"); converting them to PerItem lets two of them and a bulk
apply share books safely instead of excluding each other by ID.

`books.library.import` and `books.library.organize` move files: lock the
book (and its version group) for the move. `books.operations.revert` writes
whatever the reverted operation wrote: lock the operation's books up front;
keep it kind-wide only if it cannot list them, with that reason.
`books.library.scan-process` keeps its row (it holds its books as Subjects).

## Kinds

- `books.ai.author-merge-apply` (reasonNotConverted)
- `books.ai.author-scan-apply` (reasonNotConverted)
- `books.entities.author-merge` (reasonNotConverted)
- `books.entities.author-reclassify` (reasonNotConverted)
- `books.entities.resolve-production-author` (reasonNotConverted)
- `books.itunes.clone-into-library` (reasonNotConverted)
- `books.library.ai-parse` (reasonNotConverted)
- `books.library.bulk-write-back` (reasonNotConverted)
- `books.library.folder-auto-scan` (reasonSubjects)
- `books.library.import` (reasonNotConverted)
- `books.library.organize` (reasonNotConverted)
- `books.library.organize-when-scanned` (reasonNotConverted)
- `books.library.purge-soft-deleted` (reasonNotConverted)
- `books.library.scan-process` (reasonScan)
- `books.library.transcode` (reasonNotConverted)
- `books.library.write-back-pending` (reasonNotConverted)
- `books.metadata.apply-when-scanned` (reasonNotConverted)
- `books.metadata.batch-apply-refusals-reset` (reasonNotConverted)
- `books.metadata.batch-save` (reasonNotConverted)
- `books.metafetch.asin-backfill` (reasonSubjects)
- `books.metafetch.asin-backfill-books` (reasonSubjects)
- `books.metafetch.description-backfill` (reasonSubjects)
- `books.metafetch.explicit-backfill` (reasonSubjects)
- `books.metafetch.genre-backfill` (reasonSubjects)
- `books.operations.revert` (reasonNotConverted)
- `books.reconcile.apply` (reasonNotConverted)
- `books.scheduler.metadata-upgrade` (reasonNotConverted)
