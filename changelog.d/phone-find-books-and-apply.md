### Added

- Phone app (`/books/m`): find any book. Home has a "Find a book" box and a
  Find books screen that takes the Library search grammar, lists the newest
  books with no query, and has quick searches for books that still need
  work (no metadata yet, matches to review, marked no match, no cover, not
  written to files). Tap a book to open it.
- Phone book page: the apply now reports whether it landed (or the gate's
  reason it did not), reloads the book and offers Undo. A match whose ASIN
  differs from the book's asks first and can then be applied over it, as on
  the desktop. "No match" and "Search again, skip the cache" are on the page.
  Match cards show the cover and warn when the length or language differs.

### Fixed

- Phone book page showed search scores unscaled ("score 2"); it uses the
  desktop's scale now. The metadata search sits above the file list, which
  shows the first 10 files until asked.
