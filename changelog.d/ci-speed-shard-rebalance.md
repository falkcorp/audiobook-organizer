### Changed

- CI: fixture shards 6 to 7 and core short shards 3 to 4, with the fixture and core weights re-measured from run 49129463651 (internal/books 4,149 s, books/cutover 1,690 s; core kernel 1,171 s and executor 1,110 s, which stale weights had put in one shard). Fixture shards now run two slices at a time beside the whole packages at -p 1 (`FIXTURE_SLICES`, still three test binaries at once), where shard 5/6 used to run its three heavy slices back to back for 29 minutes. Expected critical path: about 21 minutes (the root short shards), down from 33.5.
