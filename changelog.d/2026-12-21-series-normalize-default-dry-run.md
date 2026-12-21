### Fixed

- `dedup.series-normalize` now runs as a dry run when the request does not say `dry_run`, like every other op that renames or merges (opmode.ResolveDryRun). The scheduler's run asks for the writes explicitly, so scheduled cleanups are unchanged.
