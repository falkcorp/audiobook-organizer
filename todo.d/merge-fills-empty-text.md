- [ ] Fill empty text fields in merges: `reconcile.MergeBookMetadata` and
  `dedup_books` copy a reader, cover and other text only when the target is nil, so
  a book holding "" (left by undos before 2026-12-25) never gets the value.
