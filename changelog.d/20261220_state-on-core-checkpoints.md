### Changed

#### Resumable jobs keep progress and hash journals with their task runs

Imports, deduplication, maintenance and bulk write-back now save progress on
the running task. Interrupted jobs can still read earlier checkpoints. File
hash backfills flush each chunk journal before storing hashes so a restart
can recover rows missing from the report.
