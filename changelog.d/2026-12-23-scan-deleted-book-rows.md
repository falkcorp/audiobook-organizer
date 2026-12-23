### Fixed

- A library scan now gives a book its files even when a deleted book left the
  file records behind. Before, the scan wrote to the deleted book's records,
  reported the files as added, and did the same again on every later scan, so
  the book stayed without them.
