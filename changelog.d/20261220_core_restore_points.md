### Added

#### Local database restore points for write runs

Core can now take a hard-linked snapshot while a backup archive is being
written. Up to five unpinned snapshots are kept for 48 hours. Runs can
release them immediately or pin them longer. The offline restore command
accepts a point by name and requires loss confirmation for in-place restores.
