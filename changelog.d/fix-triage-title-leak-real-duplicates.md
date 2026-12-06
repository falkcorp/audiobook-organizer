### Fixed

- `maintenance.dedup-exact-triage` no longer labels real duplicates as purgeable `title_leak`. A pair whose books share an ISBN-10, ISBN-13 or ASIN, or whose runtimes agree within 2%, is now `genuine` (kept for review), and a title-leak-shaped pair with an unknown or unreliable runtime on one side goes to `unknown` (review) instead of the purge. A production dry run on 2026-12-06 found three of the five sampled `title_leak` pairs were real duplicates (one sharing ISBN-13 and ASIN), so an `apply: true` run would have dismissed real duplicates from the review queue.
