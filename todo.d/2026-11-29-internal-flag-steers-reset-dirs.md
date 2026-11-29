- [ ] **INTERNAL-FLAG-RESET-DIRS** Stop the internal-flag operations route
      from steering the factory-reset hook's directories.
      `POST /api/v1/operations/set-internal-flag` (settings.manage) writes
      stored `setting:` rows. The factory-reset hook (`internal/books/reset_hook.go`
      `resetDirs`/`storedDirs`) prefers the stored `root_dir` and
      `openlibrary_dump_dir` over the effective config, so a stored row can
      change which directories a reset removes. `configResidual` reads these
      rows too. It cannot set an owner or OIDC trust on the sign-in build,
      where the effective config comes from core.
      Fix: the reset hook reads only the effective config, and the route
      refuses keys that core config owns. Add cells for both.
      Found by the S1 auth review on 2026-11-29; it is on the owner's list.
