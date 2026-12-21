### Added

- Phone app (`/books/m`): Apply, Review and Dupes each have a Filters panel that
  starts collapsed, with the desktop's filters (Apply: title, provider, minimum
  match score, order and the review switches; Review: kind and search; Dupes:
  search, confidence band, layer, both unmatched). Filters are remembered.
- Phone review cards list every file in the group with its track number,
  length, size and the group's total length, so "combine these tracks" can be
  judged on the phone. Tapping a file opens that book. The decision is picked
  on the card (combine, keep separate, link as editions), so holds the
  classifier could not decide are actionable on the phone too.
- Phone book page shows the cover (tap to enlarge), genre, language, years,
  ASIN, audio format, description and every file in track order.

### Fixed

- Phone Apply showed the match score unscaled ("score 2" for the desktop's
  190); it now uses the desktop's scale, which the new minimum score filter
  also uses.
