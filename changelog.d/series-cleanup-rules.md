### Fixed

- A series that is the book's own title keeps its number: "Fahrenheit 451",
  "From a Buick 8" and "Ready Player One" are no longer offered as series
  "Fahrenheit" / book 451 in the metadata apply window, and the library-wide
  series cleanup flags them instead of cutting them.
- "Book 2 of 6" and "#3 of 9" now mean book 2 and book 3.
- Short all-caps tags ("SAO 05", "FK 3") and the author's own name or surname
  ("Pratchett 05") are no longer turned into series, and "Part One" style
  names are no longer cut to a series called "Part".
- The series cleanup holds a trailing number word ("Ready Player One") to the
  same backing-up rule as a bare number, reads each series' books on a
  bounded worker pool, and fails its plan instead of guessing when a series'
  books cannot be read.
