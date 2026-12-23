### Added

- The two file-record repairs can now be proven by content when a record's own
  size is missing or was taken from the wrong file. `repoint-book-file-rows`
  takes `new_file_hash` and `old_file_hash`, and `move_book_path` moves a
  single-file book's own path along with its record (the undo puts both back).
  `dedupe-book-file-rows` takes `wrong_file_proof` for a `wrong_file` removal.
  Both files are hashed again just before the write, and nothing changes unless
  each is exactly the file named.
