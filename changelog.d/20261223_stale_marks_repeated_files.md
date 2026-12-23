### Fixed

- The stale merged mark repair counts a file that a book holds twice only once
  when it compares two books' lengths. A complete book is no longer held as a
  possible fragment because the old copy repeats its tracks, and a fragment that
  repeats its own tracks is no longer taken for the whole book.
