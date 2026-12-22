### Fixed

- Backups report progress while they hash, write and check an archive. They reported
  nothing, so the task watchdog canceled any backup slower than 2 hours, however far
  along it was (strike `never_reported`). The run now also shows its step and how much of
  it is done. The same goes for `core.backup.verify` and for staging a restore.
