### Changed

- Backups now run on the platform core (F8-04a flip). The core backup service
  is built at boot and serves `/api/core/v1/backups*` (list, create, delete,
  download, import, restore, revert, pending restore). The old
  `/api/v1/backup/*` routes are gone. Settings > Backups uses the core routes:
  a new backup is started as a task and shows up in the list when it finishes,
  and a restore is staged and applied after a restart.
- The pre-organize safety backup goes through core
  (`Ensure(6h, "pre:books.organize")`) instead of writing a legacy archive.
- Scheduled `core.backup.create`, `core.backup.verify` and `core.backup.prune`
  tasks, plus `core.backup.stage-restore`, are registered with the task engine.

### Removed

- HEAD's gin backup handlers, its live restore stager
  (`internal/backup.StageRestore`) and the books per-request restore stager.
  Books now supplies only a before-stage hook, which discards the HNSW
  clean-stop marker.
