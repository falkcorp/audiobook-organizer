<!-- file: docs/agent-tasks/mcp-server/TASK-11-imports.md -->
<!-- guid: ce7be416-4fcf-4036-a585-06113e748584 -->

# TASK-11: import tools

**Model:** Opus · **Effort:** M/L · **Topic:** `mcp-imports` · Needs TASK-10's preview store. Start with [README.md](README.md).

## What exists (verify)

- `importer.ImportFolder` (`internal/importer/folder.go`): one folder that directly holds one
  book's audio. It checks the allowed folders, links, partial downloads and duplicates, reads
  the files, then creates the book. Synchronous, and slow on a large folder.
- `ImportFolderHandler` publishes the imported event and may queue `library.organize`
  (`import_folder.go`); an explicit organize needs `library.organize`.
- `listPendingFolders` (`internal/server/library_pending.go`): folders the scan found and has not
  taken in, hidden names left out.

**Never start `books.library.import` or a scan from a tool.** Both can work on far more than the
folder named.

## Build

1. Split `ImportFolder` into `PlanFolder` (every check and read, no write) and the commit. The
   commit repeats the duplicate and partial-download checks under the folder lock; the plan's
   answer may be minutes old. The route's answers must not change.
2. `list_importable`: pending folders with guessed title, author, file count, size and why one is
   held. Paths relative to the import root.
3. `preview_import`: guessed title, authors, files, length, whether a book like it is already in
   the library (say which), and whether files would be moved. A folder the caller names must pass
   the same allowed-folder check; the refusal is the same sentence whether the folder exists or
   not.
4. `import_book(preview_id, organize?)`: the commit, the event and the optional organize, through
   one function shared with the route. If it takes longer than 60 seconds, answer "still
   importing" and let `job_status` report it: a client gives up on a long call, and the import
   must not be cancelled half way by that. Repeating the call answers with the book the first one
   made.
5. `job_status`: only runs this person started through a tool.
6. Group Imports, permission `scan.trigger`.

## Tests

Preview writes nothing (compare the store before and after); two imports of one folder make one
book; a client that hangs up does not leave a half-made book; partial download, nested audio, a
link out of the root, a duplicate; a hidden pending folder is not listed.

## As built

- `PlanFolder` does the quick checks and does not read the files through, so a preview of a large
  folder answers at once. Damaged files and hard links to files the library has show at
  `import_book`, which refuses before it creates anything. For the same reason the preview shows
  no length.
- The preview keeps a print of the files' names, sizes and times. `import_book` refuses when it
  no longer fits.
- `import_book` waits 45 seconds, then answers "importing". The job id is the preview id. Jobs are
  kept in memory: the last 20 finished ones of each person, until a restart.
- The route and the tools share `ImportFolderHandler.Import`.
