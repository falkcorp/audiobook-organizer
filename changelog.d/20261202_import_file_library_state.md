### Fixed

- A book added through `POST /api/v1/import/file` is now created with `library_state` `imported`, the state a scan gives a new book (`scanner.LibraryStateImported`, now exported). The importer used to create it with no state at all; with `organize` off nothing ever assigned one, so every state test (the Audiobookshelf surface lists only `organized` books) read it as not organized and no state-filtered view could find it.
- The comment on `absItemFilterBase` said the `organized` test drops rows whose file is not in the managed library. It is a state test, not a location test; the comment now says so.

### Changed

- **Behaviour change:** `organize` on `POST /api/v1/import/file` is now a tri-state (`importer.ImportFileRequest.Organize` is a `*bool`). An explicit `true` or `false` behaves exactly as before. An OMITTED (or `null`) value now follows the `auto_organize` setting instead of meaning "do not organize", and `auto_organize` defaults to on, so a script that never sent `organize` will now queue a `library.organize` run for each imported book, which moves files. Send `"organize": false` to keep the old behaviour. The setting is read per request (`NewFilesystemHandler` takes a `func() bool` instead of the `bool` it captured at startup), so changing it in settings takes effect without a restart. The web client always sends an explicit value and is unchanged; the Deluge discovery import passes `new(false)` explicitly.

### Added

- `maintenance.import-library-state`, a Repairs-lane fixer (imports group) that gives the books created before this fix, which have no `library_state`, the state `imported`. The plan is the dry run and applies nothing: it lists every book with a nil or empty state, applicable or held with the reason. Only live, primary books are applicable (the primary test is the ABS filter's own, so a nil flag counts as primary); retired books, non-primary versions and Battlestar Galactica books (held by this fixer) are listed held, and the framework holds iTunes and Doctor Who / Big Finish / Torchwood books. Apply takes explicit row ids from a stored plan and writes one field through the repairs Writer as a compare-and-set, journaled and undoable. It moves no file and touches no `book_file` row, and it does not make a book appear in the Audiobookshelf app (only an organize does that). It has not been run against any library.
