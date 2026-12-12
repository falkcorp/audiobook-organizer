### Fixed

- Organize no longer copies a book file row that is already flagged missing
  (and did not land) onto the new library copy. The row kept its old source
  path, so a stale row, on production a mangled nested path left by the April
  rename bug, followed the book into its fresh library folder as a live row of
  the new primary that points at no file. The row now stays on the source.
