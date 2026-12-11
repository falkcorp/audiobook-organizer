### Changed

- The diagnostics export is core's native `core.diagnostics.export`
  (F8-04a). The Diagnostics page starts it with `POST /api/core/v1/diagnostics`
  (the category picks the bundle's sections; "general" is every section) and
  downloads it with `GET /api/core/v1/diagnostics/{run}`. The bundle is built
  in core's diagnostics directory (`diagnostics/` beside the database by
  default, pruned after `core.diagnostics.retention`), redacted by core, and
  carries core's sections beside books': `books.system`, `books.library`
  (`books.jsonl`, `authors.json`, `series.json`, `batch.jsonl`), `books.logs`,
  `books.operations`, `books.versions`, `books.itunes` and
  `books.missing_fields`. Locations under the library root are written
  `<root:library>`, any other `<path>`. The directory is created by the first
  export, not at startup.
- The Diagnostics page's Error Analysis, Deduplication and Metadata Quality
  cards now export their category's sections. Before, the page's category ids
  (`errors`, `dedup`, `metadata`) never matched the server's names, so those
  three cards got the same files as no category at all.
- What a bundle shows is unchanged: operation rows, core runs and log lines are
  narrowed to what the person who started it may read, exactly as before
  (Repairs runs by fixer permission, user data, requester scopes and free text
  by `users.manage`). Each books section records the permissions it was
  narrowed by, and the download leaves a section out for anyone who no longer
  holds them.
- Downloading a bundle now needs the requester's own interactive sign-in: an
  API key can start one but not download it, and only the person who started
  it (or an administrator) can download it. The export's category no longer
  changes the AI batch prompt inside `batch.jsonl` (always "general"), and the
  description field is no longer sent with an export.
- `module.Registrar.Diagnostics` declares a module's bundle sections, and
  `diagnostics.RequireOnDownload` lets a section record extra permissions the
  download re-checks.

### Removed

- `POST /api/v1/diagnostics/export` and
  `GET /api/v1/diagnostics/export/:operationId/download`, the interim export
  backend (`diagnostics.InterimExport`, `app.InterimBackends.Export`) and its
  sidecar files in the temp directory.
