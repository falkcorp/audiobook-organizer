- [ ] **DEDUP-IMPORT-GOROUTINES** Bound the post-import dedup check. With
      `dedup.on_import_via_scheduler` off (the default), every created book
      starts its own `CheckBook` goroutine, with no limit:
      `Server.fireDedupOnImport` (`internal/server/server_search.go`), the
      importer (`internal/importer/service.go`) and the re-check after a
      metadata apply (`internal/metafetch/service.go`). A 500-book import
      starts 500 checks at once, against the CLAUDE.md concurrency rule
      (bounded pool, and no two workers merging the two halves of one pair).
      This is existing prod behaviour, not part of the tasks flip (F5-18): the
      flip leaves these three paths unchanged. Fix it separately, collecting a
      run's books into one bounded, pair-safe pass.
