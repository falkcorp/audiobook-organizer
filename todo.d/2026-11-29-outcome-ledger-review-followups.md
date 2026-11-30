- [ ] **META-C1-WRITEBACK-HANDLER-TEST** No handler test pins that a single-book
      apply with `write_back=false` reaches the file work as `writeTags=false`:
      forcing `shouldWriteBack` to true in
      `internal/server/handlers/metadata/book_scan_lock.go` leaves every
      `TestApplyAudiobookMetadata_*` green. The metafetch side is pinned by
      `TestFinishApplyFileWork_WritesTagsOnce`. Add a seam or fake for
      `FinishApplyFileWork` and a test that fails when the flag is dropped.
- [ ] **META-C1-PROVENANCE-HASH-COST** `metafetch.withProvenance` now sets
      `Provenance` on every metafetch tag write, so `fileops.WriteTagsSafe`
      hashes the whole file with SHA-256 before and after each write and appends
      two file-ledger events, including files with no `book_file` row (which
      skipped hashing before). WriteTagsSafe's own comment says this hashing
      dominated tag-write cost on network storage. Measure a bulk write-back
      before and after and decide whether the no-row case should skip
      provenance.
- [ ] **META-C1-WRITEBACK-COVER-EMBED** With `write_back=false` an apply still
      embeds the cover art (`finishFileWork` -> `embedCoverInBookFiles`), which
      rewrites the audio files. This was true before the outcome-ledger PR and
      holds for the single and batch paths alike. Owner decision: should
      `write_back=false` also skip the embed?
- [ ] **META-C1-FOLD-ORDER-TEST** `TestFold_MinRecentKeepsMoreThanTheWindow`
      checks only how many rows stay recent, not that they are the newest ones.
      Assert the kept rows' timestamps so a key-order regression in `failID`
      fails a test.
- [ ] **META-C1-MERGE-IDENTITY-RACE** `TestMergeIdentity_RealCoreSealRefusesATamperedPrincipal`
      (`internal/books/identity_user_merge_test.go`) swaps the global
      `usermerge.DefaultGrants` while a worker in
      `internal/plugins/maintenance/user_merge.go` reads it; `-race` flagged it
      once on llm1. Inject the grants instead of swapping the global.
