### Fixed

- Converting a book to M4B no longer overwrites a file that already has the
  output's name. Another book's or edition's `.m4b` in the same folder, or the
  book's own `.m4b` when it is re-encoded, used to be replaced without a trace.
  The existing file is now kept and the output is saved beside it as
  `<name>_copy1.m4b` (or the next free number).
- A conversion no longer mistakes another edition's `.m4b` in the same version
  group for its own earlier output and reports a conversion that never ran.
- Conversions of two same-named books in one folder no longer share a temporary
  file.
