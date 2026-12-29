### Added

- "Manual import" on the Library page now says what came of an import: how many books were found, imported and already in the library, which files were left out and why (an unfinished download, for example), and which failed. New books are links. The path can be picked from the server's folders, the dialog can be closed while the import runs, and `/library?import=1&import_path=...` opens it with a path filled in.

### Fixed

- "Manual import" of a single file found nothing and reported success. It now imports that file and leaves the files beside it alone.
- "Manual import" of a path that does not exist now says so instead of finishing with nothing imported.
