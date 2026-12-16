### Fixed

#### Audiobookshelf shows Audible genres and separate authors

- The Audible provider set no genre: its categories were kept only as
  lower-cased book tags, and the Audiobookshelf feed lists the book's genre
  field, so 34,152 of 34,166 books showed no genre. Audible (and the ASIN
  identity lookup, which now requests `category_ladders`) now report the top
  of each category ladder as the genre, stored in `Book.Genre` as a
  `"; "`-joined list (`util.JoinGenres` / `util.SplitGenres`), because
  Audible's "Mystery, Thriller & Suspense" carries a comma. The
  Audiobookshelf item mapper, the genre filter and `filterdata` read the
  field through `util.SplitGenres`; `filterdata` now offers each genre once
  with its books summed, not each stored combination.
- New task `books.metafetch.genre-backfill` ("Update book genres from
  Audible"): looks each book up by its own ASIN and sets its genre to
  Audible's genres, replacing any other value and filling empty ones. Skips
  books with no ASIN, a locked genre, trashed, merged and manual-only books,
  replaced ASINs and products with no category. Records history per book;
  preview first; resumes from a page checkpoint.
- Combined author credits ("J.N. Chaney, Terry Maggert", "Alexey Osadchuk,
  Andrew Schmitt - translator"; 691 books on production) came from the
  metadata apply re-splitting a provider's ", "-joined author string, which
  only splits into authors that already exist. Audible, Audnexus, Google
  Books, Open Library and Hardcover now also return the author list
  (`BookMetadata.Authors`, carried on `MetadataCandidate.Authors`), with
  contributor credits ("- translator") dropped, and the apply credits each
  listed author on their own.
- `maintenance.repair-combined-author-credits` now splits a combined record
  whose extra names are contributor credits written "Name - role" (Audible's
  form) into its authors and drops the contributor credits, as a review row
  (class `contributor_role`), instead of holding it.
