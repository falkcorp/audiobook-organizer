### Fixed

- Dedup exact triage no longer marks a same-title pair as a purgeable `title_leak` when one book's runtime is 2x or 3x the other's (within 2%). On prod (2026-12-07) 7 of 24 sampled `title_leak` pairs were real duplicates of this shape: one book held the same audio file twice. They now go to review (`unknown`).
