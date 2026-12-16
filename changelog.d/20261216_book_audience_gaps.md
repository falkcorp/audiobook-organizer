### Added

#### Hidden and explicit books leave the filter panel and author/series pages

For anyone but the owner, the Library filter panel's genre, language and tag
counts, the author and series lists, a single author's book count, and the
author and series totals no longer count hidden books (or explicit ones until
the user opts in). A value whose only books are hidden drops out of the panel.

#### "Update explicit flags from Audible" task

A new task (`books.metafetch.explicit-backfill`) looks up each book with an
ASIN on Audible and stores its explicit flag, so books imported before the
flag existed get it without a full metadata refresh. It never overwrites a
flag the owner set by hand, keeps each book's updated time, and runs as a
preview first. Run it once after the release that carries it.
