### Added

#### Process pending audiobook folders in small batches

Background scan workers check file snapshots before reading tags and defer
folders that are still changing. Completed folders leave the pending queue.
