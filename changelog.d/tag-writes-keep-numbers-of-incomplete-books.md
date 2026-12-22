### Fixed

- Writing tags no longer hides that a book is missing parts. Files were
  numbered by their place in the list, so parts 1-9 and 20-40 of 40 were
  tagged 1/30 to 30/30 and looked like a whole book. When the files' own
  numbers (in the tags, or else in the names) show a gap or a larger total,
  they are now kept, and the log says that parts are missing. Whole books and
  books without numbers are still numbered 1 to N. (#5756)
