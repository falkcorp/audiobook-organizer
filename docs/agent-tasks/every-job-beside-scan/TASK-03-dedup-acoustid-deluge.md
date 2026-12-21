<!-- file: docs/agent-tasks/every-job-beside-scan/TASK-03-dedup-acoustid-deluge.md -->
<!-- guid: 7b775989-a43f-4041-8bc9-3ffed341f9ab -->

# TASK-03: Dedup, AcoustID and Deluge kinds lock per book

**Model:** Opus · **Priority:** P2 · **Depends on:** README read

`books.dedup.candidate-merge` is already converted: its merge hook
(`Server.lockBooksForMerge`, `internal/server/dedup_merge_job_on_core.go`)
is the pattern for every merge-shaped kind here (`book-merge`,
`book-combine`, `split-book-bulk-merge`, `auto-resolve`): lock the pair or
cluster plus version groups in one call per merge. Switch that hook to
`booklock.Hold` while there.

`check-book` runs on every import (debounced): converting it matters most for
side-by-side imports. AcoustID kinds write fingerprints per file: lock the
file's book.

## Kinds

- `books.acoustid.backfill` (reasonNotConverted)
- `books.acoustid.fingerprint-duration-repair` (reasonNotConverted)
- `books.acoustid.fingerprint-rescan` (reasonNotConverted)
- `books.acoustid.lookup-online` (reasonNotConverted)
- `books.acoustid.lsh-backfill` (reasonNotConverted)
- `books.acoustid.reset-all` (reasonNotConverted)
- `books.dedup.auto-resolve` (reasonNotConverted)
- `books.dedup.book-combine` (reasonNotConverted)
- `books.dedup.book-merge` (reasonNotConverted)
- `books.dedup.build-isbn-index` (reasonNotConverted)
- `books.dedup.check-book` (reasonNotConverted)
- `books.dedup.full-scan` (reasonNotConverted)
- `books.dedup.quarantine-chapter-artifacts` (reasonNotConverted)
- `books.dedup.series-dedup` (reasonNotConverted)
- `books.dedup.split-book-bulk-merge` (reasonNotConverted)
- `books.deluge.centralize` (reasonNotConverted)
- `books.deluge.link-backfill` (reasonNotConverted)
