### Changed

#### Book search runs on core's full-text index (F7-09 flip, stage 3d)

- Book search, playlists, collections, facets and the search metrics now
  read books' index on core's engine
  (`<db parent>/index/books/books.bleve`) instead of HEAD's
  `library.bleve`. Every book write marks the book dirty in its own
  commit, and core's reconciler indexes it. The index is rebuilt from the
  store on the first boot. Until the rebuild finishes, search uses the
  store scan, as HEAD did while its index rebuilt.
- HEAD's Bleve index, its write queue, the dirty set and the background
  backfill are deleted (ruling R20). `library.bleve` is left on disk, and
  R3 deletes it.
- The description length limit
  (`modules.books.search.bleve_description_max_chars`) is read for each
  document. A change takes effect without a restart.
- An author or series rename marks the renamed books dirty in batches of
  256.
- A search can now page past 10,000 results. Results past that point are
  not ordered by score.
- The metrics `search_index_dropped_total` and
  `search_index_dirty_backlog` are removed with the queue that fed them.
  No dashboard or alert reads them.

### Fixed

- Loading the library now reloads core's library registry after the
  commit (`Bind`). Without this, a fresh store did not see its first saved
  root.
