### Changed

#### F7-09 dark pre-PR: derived-index rule, term-searcher cap, library roots, metadata concurrency

Groundwork for the F7-09 flip; nothing in production reads any of it yet.

- The kernel's derived-index check (P7) accepts an index rebuilt by a named
  core task (`core.index.rebuild`) with no Load hook and no build task of its
  own (ruling R17), and step (3a) leaves such an index to the index engine.
  Books' derived catalog now validates: the full-text index names the core
  rebuild, memdb and chromem get Load hooks that rebuild them every boot (as
  HEAD does), and memdb, hnsw and chromem get their `books.derived.<name>.build`
  tasks.
- New `core.index.max_term_searchers` setting for the full-text engine's
  per-search term-searcher cap. Core defaults to 1024; books raises it to
  1,048,576 (HEAD ran with no cap) until a production-copy measurement sets it.
- `core.library.roots` and `core.library.mappings` are typed and validated
  instead of raw JSON.
- The M6 cutover carries a metadata source's `rate_limit.max_concurrent` into
  the instance's `Limits.MaxConcurrent` instead of dropping it, and the books
  metadata adapters default to 2 in flight per source, HEAD's default.
