### Added

- `dedupe-book-file-rows` can remove a named file record that points at another
  book's audio when a second record in the same book already holds the right
  file (`remove_row_ids` with `wrong_file: true`). It needs proof from the
  recorded size, works on records in the iTunes tree, and never touches a file.
- The same job can put back records an earlier run deleted (`restore_from_op`
  with `restore_row_ids`).
