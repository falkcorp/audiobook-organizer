### Added

- "Fix junk titles" accepts a list of books and the titles a person chose for them
  (`titles`: `book_id`, `from`, `to`). It retitles only those books, skips one whose
  title changed or is locked, and undoes like any other run.
