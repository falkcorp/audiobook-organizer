### Fixed

- The daily full database backup (`core.backup.create`) runs again after a restart
  interrupts it. It was dropped, and the schedule had already moved on a day, so an app
  that restarted at backup time every evening made no backup at all. A run makes one
  archive however often it is interrupted, and first removes the partial files and
  database copies a killed run left.

### Added

- A warning on every page (and on the phone app's Home) for admins when no full database
  backup has succeeded for over a day. It comes from the new health token `backup_overdue`
  on `core.backup.age`, which `GET /api/v1/system/status` lists under `degraded`.
