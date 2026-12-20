### Fixed

- Dupes cleanup no longer calls a one-file copy a "part" of a bigger book when that file is byte-for-byte one of the bigger book's files (a folder holding the same book several times). Those pairs stay in review as real duplicates.

### Added

- The stale-dupes cleanup (`dedup.drain-stale`) takes `reasons`, so the safe buckets (trashed/merged books, chapter fragments) can be cleared while pairs from looser rules stay pending. A filtered run never sets the done flag; the flag moved to v4 for the whole-book reasons.
