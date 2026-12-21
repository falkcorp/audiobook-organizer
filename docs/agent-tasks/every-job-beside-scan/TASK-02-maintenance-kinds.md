<!-- file: docs/agent-tasks/every-job-beside-scan/TASK-02-maintenance-kinds.md -->
<!-- guid: 0ee1df32-6ebd-4df2-a9a5-e35961be89cb -->

# TASK-02: Maintenance kinds lock per book

**Model:** Opus · **Priority:** P2 · **Depends on:** README read

77 kinds, defined in `internal/plugins/maintenance/kinds_t6_g*.go` and
`internal/maintenance/jobs/kinds.go`. Most already loop with a worker pool
(`items(...)` / `registry.RunItems`) whose options take per-item `Refs`
(credits backfill, `credits_backfill.go`, is the worked example). Split the
work by kind group file (g1..g7, jobs) into PRs of 10-15 kinds each; one PR
per group keeps reviews readable.

Per kind: apply the README recipe. Kinds that run on a schedule go first
(they are the ones that actually overlap the scan):
`author-split-scan`, `book-atpath-index-backfill`, `book-hash-index-repair`,
`malformed-m4b-remux`, `malformed-m4b-transcode`, `movement-atom-cleanup`,
`purge-deleted`, `resolve-production-authors`, `trash-cleanup`.

Index-rebuild kinds that write every book's index entry in one pass
(`ident-index-rebuild`, `book-atpath-index-backfill`) may keep a row if they
have no per-book unit; say so in the row's reason.

## Kinds

- `books.maintenance.author-conjunction-repair` (reasonNotConverted)
- `books.maintenance.author-duplicate-merge` (reasonNotConverted)
- `books.maintenance.author-id-repair` (reasonNotConverted)
- `books.maintenance.author-path-link` (reasonNotConverted)
- `books.maintenance.author-split-scan` (reasonNotConverted)
- `books.maintenance.author-strip-merge` (reasonNotConverted)
- `books.maintenance.auto-match-transcribed` (reasonNotConverted)
- `books.maintenance.backfill-book-files` (reasonNotConverted)
- `books.maintenance.backfill-file-hashes` (reasonNotConverted)
- `books.maintenance.backfill-metadata-source-hash` (reasonNotConverted)
- `books.maintenance.book-atpath-index-backfill` (reasonNotConverted)
- `books.maintenance.book-hash-index-repair` (reasonNotConverted)
- `books.maintenance.booksig-recovery-audit` (reasonNotConverted)
- `books.maintenance.booksig-sidecar-migrate` (reasonNotConverted)
- `books.maintenance.build-folder-book-files` (reasonNotConverted)
- `books.maintenance.bulk-deluge-import` (reasonNotConverted)
- `books.maintenance.bulk-write-back` (reasonNotConverted)
- `books.maintenance.chapters-backfill` (reasonNotConverted)
- `books.maintenance.cleanup-series` (reasonNotConverted)
- `books.maintenance.dedup-books` (reasonNotConverted)
- `books.maintenance.dedupe-book-file-rows` (reasonNotConverted)
- `books.maintenance.duration-backfill` (reasonNotConverted)
- `books.maintenance.enrich-book-files` (reasonNotConverted)
- `books.maintenance.extract-wav-clips` (reasonSubjects)
- `books.maintenance.extract-wav-clips.batch` (reasonSubjects)
- `books.maintenance.fix-author-narrator-swap` (reasonNotConverted)
- `books.maintenance.fix-read-by-narrator` (reasonNotConverted)
- `books.maintenance.fix-version-groups` (reasonNotConverted)
- `books.maintenance.folder-cover-backfill` (reasonNotConverted)
- `books.maintenance.fs-regroup-xml` (reasonNotConverted)
- `books.maintenance.ident-index-rebuild` (reasonNotConverted)
- `books.maintenance.intro-migrate-single-file` (reasonSubjects)
- `books.maintenance.intro-migrate-single-file.batch` (reasonSubjects)
- `books.maintenance.malformed-m4b-remux` (reasonNotConverted)
- `books.maintenance.malformed-m4b-transcode` (reasonNotConverted)
- `books.maintenance.mark-missing-files` (reasonNotConverted)
- `books.maintenance.merge-chapter-groups` (reasonNotConverted)
- `books.maintenance.merge-same-path-dupes` (reasonNotConverted)
- `books.maintenance.missing-file-repoint` (reasonNotConverted)
- `books.maintenance.move-book-file-rows` (reasonNotConverted)
- `books.maintenance.movement-atom-cleanup` (reasonNotConverted)
- `books.maintenance.name-identifiers-backfill` (reasonNotConverted)
- `books.maintenance.normalize-primary-flags` (reasonNotConverted)
- `books.maintenance.probe-directory-books` (reasonNotConverted)
- `books.maintenance.prune-book-snapshots` (reasonNotConverted)
- `books.maintenance.purge-deleted` (reasonNotConverted)
- `books.maintenance.purge-empty-authors` (reasonNotConverted)
- `books.maintenance.purge-empty-narrators` (reasonNotConverted)
- `books.maintenance.purge-unknown-author-duplicates` (reasonNotConverted)
- `books.maintenance.recompute-book-aggregates` (reasonNotConverted)
- `books.maintenance.recover-missing-files` (reasonNotConverted)
- `books.maintenance.refetch-missing-authors` (reasonNotConverted)
- `books.maintenance.relink-missing-to-itunes` (reasonNotConverted)
- `books.maintenance.relink-unlinked-books` (reasonNotConverted)
- `books.maintenance.repair-library-state` (reasonNotConverted)
- `books.maintenance.repair-merged-user-state` (reasonNotConverted)
- `books.maintenance.repair-transcribe-status` (reasonNotConverted)
- `books.maintenance.repoint-book-file-rows` (reasonNotConverted)
- `books.maintenance.repoint-missing-to-folder-audio` (reasonNotConverted)
- `books.maintenance.repoint-unrecorded-renames` (reasonNotConverted)
- `books.maintenance.repoint-version-primary` (reasonNotConverted)
- `books.maintenance.resolve-production-authors` (reasonNotConverted)
- `books.maintenance.retention-and-hygiene` (reasonNotConverted)
- `books.maintenance.revert-metadata-fetch` (reasonNotConverted)
- `books.maintenance.rewrite-path-prefix` (reasonNotConverted)
- `books.maintenance.scan-composer-tags` (reasonNotConverted)
- `books.maintenance.series-denumber` (reasonNotConverted)
- `books.maintenance.series-phantom-repair` (reasonNotConverted)
- `books.maintenance.split-joined-narrators` (reasonNotConverted)
- `books.maintenance.tag-backfill` (reasonNotConverted)
- `books.maintenance.title-backfill` (reasonNotConverted)
- `books.maintenance.title-repair` (reasonNotConverted)
- `books.maintenance.transcribe-book-intros` (reasonNotConverted)
- `books.maintenance.transcribe-file-intros` (reasonSubjects)
- `books.maintenance.transcribe-file-intros.batch` (reasonSubjects)
- `books.maintenance.trash-cleanup` (reasonNotConverted)
- `books.maintenance.version-group-primary-repair` (reasonNotConverted)
