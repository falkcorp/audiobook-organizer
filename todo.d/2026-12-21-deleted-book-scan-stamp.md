- [ ] **SCAN-STAMP-DELETED** Files of a book that is marked for deletion or kept
      only as a secondary source copy (prod example 01KQAX02BQRB6P8HHYQ6Q1XX41,
      "Dinosaur World 5", 19 files) are never scan-cache stamped and the book stays
      flagged needs-rescan, so every library scan queues the folder again. Decide
      whether the scan should stamp them (it read them) or the dirty-folder list
      should leave out deleted / non-primary books. Also: segment stamps rewrite
      already-stamped rows (45k stamps vs ~4.9k new cache entries on 2026-12-21);
      skip the write when mtime and size are unchanged.
