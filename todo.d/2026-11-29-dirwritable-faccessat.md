- [ ] **F4-08-DIRWRITABLE-EUID** The store-directory write check uses the effective IDs.
      `config.CheckDatabaseDirWritable` (`internal/config/dirwritable_unix.go`)
      calls access(2), which checks the real UID and GID. A process whose
      effective IDs or capabilities differ from its real ones (a setuid
      wrapper, a unit with `AmbientCapabilities`) can get a different answer
      from the one its writes get. faccessat(2) with `AT_EACCESS`
      (`unix.Faccessat(unix.AT_FDCWD, parent, unix.W_OK|unix.X_OK,
      unix.AT_EACCESS)`) checks the effective IDs instead. It needs a cell
      that runs the check where the real and effective IDs differ, or a
      written reason it cannot run in CI.
