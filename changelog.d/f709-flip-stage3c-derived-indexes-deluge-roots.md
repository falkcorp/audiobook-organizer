### Changed

#### Derived indexes at boot, Deluge's default password, env-only integration settings (F7-09 flip, stage 3c)

- The kernel now runs derived indexes at Run step (3a). A module can name a
  core task that rebuilds its index (`Registrar.DerivedIndexRebuiltBy`), and
  core's full-text rebuild is queued at boot for every index that owes one.
- A books index mark that conflicts at commit is retried with fresh marks
  instead of failing the write.
- Books has an index stager that marks changed book rows dirty and touches
  the embedding indexes. It is not installed yet.
- The core Deluge adapter logs in with Deluge's default password `deluge`
  when no password is set (ruling R22).
- Env-only integration settings, such as
  `ABO_INTEGRATIONS_DOWNLOAD_DELUGE_URL`, now take effect through ABO's
  operator-instance table.

### Fixed

- A test-scoped libroot setter now settles a pending baseline first, so a
  stale baseline from an earlier test no longer overwrites the test's
  library settings.
