### Fixed

- A library scan no longer lists a trashed book's files as a new book. It did so whenever the trashed book was stored under another path than the one scanned, and the new entry had no files, so it could not be played. A scan now leaves such files alone and does not change the trashed book.

### Added

- The summary of a scan says how many files it left alone because they belong to trashed books, and separately how many new or changed files it held back beside them, because those can be new audio. The log names their paths. Moving a new file to a folder of its own imports it.
- A folder import that is refused because of a trashed book says what helps: restore the book, or move new files to a folder of their own.
