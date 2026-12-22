### Fixed

- The maintenance jobs' library store can look a file record up by its ID alone,
  so undoing a combine through that store can tell a cleaned-up dead record from
  one that moved to another book.
