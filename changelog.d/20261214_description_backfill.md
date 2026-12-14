### Added

#### Description backfill replaces old Audible teasers with the full text

- New task `books.metafetch.description-backfill` ("Replace Audible teaser
  descriptions with the full description"). Before #5323 the Audible
  provider stored `merchandising_summary`, a one- or two-sentence teaser, as
  the description, and a fill-only fetch never replaces a non-empty one. The
  task looks each book up on Audible by its own ASIN and rewrites the
  description only when it is exactly that product's teaser (entities
  decoded, whitespace ignored, so the old tag-stripped form matches), the
  product answering is the ASIN asked for, and Audible has a longer full
  description. Hand-edited descriptions, ones from other sources, locked
  fields, trashed or merged books and the manual-only libraries are left
  alone. Each write records a metadata-history row. Preview lists what would
  change; it resumes from a page checkpoint after a restart
  (`internal/plugins/metafetch/description_backfill.go`).
- `metadata.AudibleIdentity` now carries `Description` and `Teaser`.
