### Added

#### Book descriptions are updated from Audible's full text

- New task `books.metafetch.description-backfill` ("Update book descriptions
  from Audible"). Before #5323 the Audible provider stored
  `merchandising_summary`, a one- or two-sentence teaser, as the description,
  and a fill-only fetch never replaces a non-empty one. Per the owner, Audible
  is the description source for every book it carries: the task looks each
  book up by its own ASIN and sets the description to Audible's full
  description, replacing the teaser or any other text and filling empty ones.
  It skips books with no ASIN, a locked description, trashed or merged books,
  the manual-only libraries, books Audible answers with a different product,
  and books already holding Audible's text. Each write records a
  metadata-history row. Preview lists what would change (marking old
  teasers); it resumes from a page checkpoint after a restart
  (`internal/plugins/metafetch/description_backfill.go`).
- `metafetch.asin-backfill` now also writes the matched product's full
  description on a book it writes an ASIN or ISBN to, unless the description
  is locked.
- `metadata.AudibleIdentity` now carries `Description` and `Teaser`.
