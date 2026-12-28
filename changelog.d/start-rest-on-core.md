### Changed

- Author merges and reclassifications, series renames, AI author scans, diagnostics, user merges, the trash purge, activity-log compaction and the maintenance jobs start on the new job system directly instead of through the old one.

### Fixed

- `repoint-version-primary` writes only when the request says both `apply: true` and `dry_run: false`, as its description promises. Since the switch to the new job system either one alone made it write.
