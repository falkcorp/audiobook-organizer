### Fixed

#### A book with a second copy of its file gets both files updated

A book with one file record can have a `file_path` that names another file which also exists. The tag write-back and the cover embed wrote only the file at `file_path` and counted the book as written, while listeners are played the recorded file, which kept its old tags. Both files are now written, and the book stays pending until every write succeeds. A file at `file_path` that another book records is left alone. Linked copies follow the same rule. "Fix files that hold an old author or series" reads both files, and the book page and the audio sample read the recorded one. The rule is in `internal/metafetch/book_copies.go`. (#6069)

### Added

#### The book shape report lists books with a second copy

`books.maintenance.book-shape-report` has a new finding, `second-copy-at-book-path`: the book's path is an audio file its records do not name, and a recorded file exists too. It gives both paths and sizes. (#6069)
- A linked entry whose file is no longer on disk, for example because a rename moved the file both
  entries named, no longer counts as a failed write and keeps the book waiting to be written.
