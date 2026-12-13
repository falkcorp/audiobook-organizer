### Fixed

#### Book descriptions from Audible are no longer cut short

- The Audible provider read `merchandising_summary`, Audible's one- or
  two-sentence store teaser, as the book's description, so every description
  filled from Audible (and served to Audiobookshelf clients) looked truncated.
  It now reads the full `publisher_summary` from the same `product_desc`
  response group and falls back to the teaser only when that is empty. The
  HTML is converted to plain text with paragraph breaks and decoded entities
  instead of having its tags deleted inline (`internal/metadata/audible.go`).
- Descriptions already stored are not rewritten by this change: a fill-only
  fetch keeps an existing description, so books filled before the fix keep
  the teaser until their metadata is re-fetched.
