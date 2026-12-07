### Fixed

- The tasks cutover no longer fails on an old job with hundreds of thousands
  of per-book results. Such a job (a 2026-12-07 rehearsal found one with
  465,477 results) was written in one 467 MB piece with its record, over the
  store's 256 MB limit. All of a large job's data is now written in pieces of
  about 16 MB, and an upgrade interrupted part way through carries on.
