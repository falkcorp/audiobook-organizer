- [ ] **MANUAL-IMPORT-BUTTON** Add a manual import button that takes a file or a folder and finds everything audiobook-shaped inside it (owner ask 2026-12-02: "we need to add a manual import button ... we should be able to give it a file or folder and it find everything in that file or folder"). Goal: the owner can point the app at any path on the server, one file or a whole tree, and get every audio file under it imported, without waiting for a scan of a configured import path.

  What exists today (read from the code at origin/main, 2026-12-03):
  - Single-file import: `POST /api/v1/import/file` (`internal/server/wire_library_routes.go`, handler `filesystemH.ImportFile` in `internal/server/handlers/filesystem.go`, work in `internal/importer/service.go`, permission `scan.trigger`). Web client `importFile(filePath, organize)` in `web/src/services/api.ts`.
  - Single-file UI: the "Import Audiobook File" dialog (text field "Import file path", `ServerFileBrowser`, organize checkbox) rendered by `web/src/components/library/LibraryDialogs.tsx`, state in `web/src/pages/Library.tsx`. It takes ONE path and `handleServerBrowserSelect` only accepts directories for the import-path picker, so a folder is not a supported input there.
  - Folder route: PR #5159 (open, not on main) adds `POST /api/v1/import/folder`, which imports ONE folder as ONE book. That is not "find everything": it does not recurse into subfolders and does not split a tree into books. It has no UI.
  - PR #5152 (open) maps Deluge save paths and surfaces stranded downloads in the Deluge view. No per-download import button was found in `web/src/components/settings/DelugeSettingsTab.tsx` (UI not exercised, verify in the browser).

  Behaviour to build (one entry point for "file or folder"):
  - One request takes a server-side path. If it is a file, import that file (today's behaviour). If it is a directory, walk it recursively and find every audio file under it, then group them into books the way a scan of an import path does (reuse the scanner's grouping, do not write a second grouper).
  - Everything goes through the same importer state machine and gates a scan uses: the same import-state values, the same duplicate and identity checks, the same journal/undo entries. A manual import must not be able to create a book a scan would have refused or parked.
  - Respect the partial-download guard: a file or folder still being written (Deluge not finished, `.part` or temp names, size or mtime still moving) is skipped and reported as skipped-with-reason, never imported half-finished.
  - Respect the organize flag exactly as `/import/file` does (off = register in place, on = organize into the library folder).
  - Concurrency: a tree can be thousands of files. Probing and grouping must use a bounded worker pool (see "Concurrency" in `CLAUDE.md`), with books partitioned so two workers never touch the same book. Run it as a tracked operation with progress, not inside the HTTP request.
  - Result: a summary of found / imported / skipped (with reasons) / failed, and each imported book clickable.

  UI entry points to verify and build:
  - Library page: one "Import" button opening a dialog with a file-or-folder picker (`ServerFileBrowser` must allow choosing both), an organize toggle, and a results panel. Fold the existing single-file dialog into it rather than adding a second dialog.
  - Deluge view: a per-download "Import" button on each stranded or finished download (depends on #5152 landing), calling the same endpoint with that download's mapped path.
  - Decide with the owner whether #5159's one-folder-one-book route stays as a mode of this endpoint or is replaced by it.

  Deep link (required, "every view needs a deep link", `docs/reference/ui-deep-links.md`): the dialog state and the picked path must mirror into the query string through `useUrlState` (for example `/library?import=1&import_path=...`), be added to the inventory table in `ui-deep-links.md`, and the results panel must link to the operation and to each book.

  Acceptance criteria:
  - Picking a single audio file imports it exactly as `/api/v1/import/file` does today (regression test).
  - Picking a folder with nested subfolders imports every audio file under it, grouped into books the same way a scan would group them (test with Batman-themed fixtures only, no real library rows).
  - A file still being written is skipped with a reason and is not imported (test with a growing or `.part` file).
  - The organize flag is honoured in both modes.
  - Re-running on the same path is idempotent: no duplicate books, the second run reports everything as already imported.
  - Large trees run on a bounded worker pool and pass `-race`; the request returns an operation id immediately.
  - A reload on the dialog's deep link reopens it with the same path.
  - A Playwright test covers file mode and folder mode; the e2e mock helper in `web/tests/e2e/utils/test-helpers.ts` gets the new route.
