### Changed

- The duplicate, split-book and fingerprint buttons start their jobs on the new job system directly instead of through the old one.

### Fixed

- `POST /api/v1/series/deduplicate` without `dry_run`, or with a `dry_run` that is not true or false, merged duplicate series for real. It previews again, as documented; only an explicit `false` merges. The app itself always sends the flag.
