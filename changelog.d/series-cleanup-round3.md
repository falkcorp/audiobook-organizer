### Fixed

- The series name cleanup (`dedup.series-normalize`) no longer reads "Part 2",
  "-Part02" or "Partie 3" as a book number: those number the parts of one book,
  so the name is left alone. A series with no books no longer counts as proof
  that a number is a book number ("Fahrenheit 451" was going to become book 451
  of an empty "Fahrenheit" series). Numbers over 99 are flagged unless a series
  that holds books backs them, "Box Set, Books 21" is no longer turned into a
  series named "...Box Set, Books", and names that look like file names
  ("Listening-to-...-Scribd") or a bracketed book title are flagged instead of
  becoming new series. When several authors' rows would be renamed to the same
  new name, they are all flagged for review instead of making duplicate series.
- A Preview run of the series name cleanup now keeps its plan (counts and every
  action) as the run's result, so it can be read back from the run instead of
  only from the service journal.
