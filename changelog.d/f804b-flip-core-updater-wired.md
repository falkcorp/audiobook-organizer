### Changed

#### The core updater is wired; HEAD's gin update routes are gone (F8-04b)

- The kernel builds core's updater from `app.Options.Updater` on a boot with
  the identity flip and the tasks switch on: the `core.updater.check`,
  `core.updater.apply` and `core.updater.rollback` task kinds, the
  `c/updater/` storage owner, the `core.update.found.v1` topic, the
  `core.updater` health component and the `/api/core/v1/updater` routes
  (status, check, apply, rollback). Books hands it `CoreOptions()` (the
  published `audiobook-organizer_<OS>_<arch>` asset, the long download
  timeout and the self-test of #5307 are unchanged). Found-update
  notifications go through `Deps.Notify`; `Deps.HTTP` stays nil until
  05-updater §5U.13 item 7 is decided.
- Unattended apply stays check-only (05-updater §5U.3, §5U.8, A-6): the
  scheduled task only checks; apply and rollback are owner-started.
- An apply or rollback on a host whose binary the service cannot replace
  (for example a root-owned `/usr/local/bin` binary under `User=audiobook`)
  is refused `409 binary_not_writable` before any download or run, leaving
  nothing behind; Settings says to install updates with the deploy tooling.
- Deleted: `internal/updater` (its scheduler, registration and the options,
  which moved to `internal/books/updater_options.go`), the gin
  `GET /api/v1/update/status` and `POST /api/v1/update/{check,apply}`
  routes (they now answer 404), `updater.Install` and
  `updater.LegacySkipSelfTest`.
- Settings' update panel uses the core updater routes; the OpenAPI document
  and the generated api client carry them.
