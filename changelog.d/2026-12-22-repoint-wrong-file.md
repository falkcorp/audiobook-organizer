### Added

- `books.maintenance.repoint-book-file-rows` items take `replace_wrong_file`: a file record that points at another book's file (the August organize runs recorded any same-named file they found) can be moved to its own file. It is accepted only when the file at the record's path does not have the record's stored size and the new file does; everything else is refused as before. The wrong file stays on disk, and the old record is journaled first.
