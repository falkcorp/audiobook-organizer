### Changed

#### Import paths are books' import roots; the watcher runs on core library (F7-09 flip, stage 3b)

Import paths are now books' import roots (ruling R19). They live in
`core.library.roots`, and each root's scan statistics live in its
`rootscan:<root ID>` row.

- `POST` and `DELETE /api/v1/import-paths` write the key as the request's
  config actor. The key is admin-protected, so these routes now need an
  interactive admin, and with auth off they answer 403. Before, they needed
  `settings.manage`.
- The store's import-path CRUD is gone, along with the `ImportPathStore`
  interface.
- The path allow-list is now books' library scope, so HEAD's default
  prefixes (`/home`, `/media`, `/mnt` and so on) no longer pass.
- HEAD's `GET /api/v1/filesystem/home` and `/filesystem/browse` routes are
  deleted, as are the fileops browse service and the import-path service.
  The browse route is now core's `/api/core/v1/library/browse`.
- The auto-scan watcher now runs on core library's `Manager.Watch` (through
  `roots.Watcher`), and `internal/watcher` is deleted.
