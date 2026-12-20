### Added

#### Core tasks can save individual results and named checkpoints

A running task can insert or replace one result row with up to 64 KiB of JSON
and keep separate checkpoints for different parts of its work. The executor
rejects writes from superseded attempts. Modules can read committed rows and
checkpoints with the same permissions required to view the run.
