### Fixed

- Jobs that merge, trash or combine books now check the audio first, not only
  titles, hashes and file records (`internal/audioguard`). Two rules cover 13
  jobs: a file long enough to be a whole book is never treated as a stray piece,
  and a book whose audio is on disk but named by no file record is held instead
  of trashed.
  - Repairs and maintenance: chapter-artifact quarantine, `dedup-books`,
    merge-same-path-dupes, consolidation leftovers, retire-into, fs-regroup and
    `purge-unknown-author-duplicates` (every file must now match files of one
    live book).
  - Automatic merges: exact file hash, dedup auto-resolve and the LLM verdict
    merge wait for a person when the audio disagrees. One shared file no longer
    merges two books on its own.
  - Combine and split-book merge refuse a source with unrecorded audio.
  - `cleanup-version-groups` deletes a duplicate's file only when the kept copy
    is byte-for-byte the same. `merge-novg-duplicates` needs the same author and
    the same files, not only the same title. `mark-broken-segments` reports a
    book that still has audio but no longer trashes it. The diagnostics
    "delete orphan" action refuses a book-length file.

### Changed

- `POST /operations/cleanup-version-groups`, `/operations/mark-broken-segments`
  and `/operations/merge-novg-duplicates` are previews unless called with
  `dry_run=false`. Before, a bare POST ran them for real.
