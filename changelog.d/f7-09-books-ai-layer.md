### Added

- Books' AI layer over core's router, dark (F7-09 pre-PR). The new package
  `internal/books/aicall` implements the AI features HEAD's `internal/ai`
  exposes to the scanner, dedup, metafetch, aiscan and the maintenance ops
  (filename, audiobook, batch and cover-art parses, the author review and
  discovery, the metadata rerank, text embeddings) by capability ID on core's
  `ai.Router`, plus the dedup-review and author-dedup batch submits and the
  `BatchHandler`s that apply their results, with the apply task definitions the
  flip registers. Nothing in production builds or registers any of it; HEAD's
  path is unchanged. The interfaces it implements are the method sets the
  callers use today, and HEAD's clients satisfy them, so the flip re-types each
  caller and swaps the value.

### Changed

- Books' AI prompts, token limits and request chunk sizes moved, unchanged, to
  the new leaf package `internal/books/aiprompts`, which HEAD's `internal/ai`
  and the new layer both read, so the two paths cannot drift apart before the
  flip. No prompt text or request shape changed.
