### Changed

#### Dupes keeps the copy with chapters

Which book of a duplicate pair to keep is now decided on the server by the
library's one version rule (`internal/versionprimary`): an m4b with chapters
beats an m4b without, which beats every other format, and metadata only
decides between copies of the same kind. Before, the card's ★ and the `m` key
scored metadata only, and Merge selected / Merge everything matching fell back
to `merge.ElectPrimary`, so neither looked at chapters. Each card now says which
book to keep and why in a sentence, and shows each side's chapters and files.
Every merge sent without a keep id keeps that book. A pair whose better copy is
outside the library is held for a manual pick: no ★, `m` refuses with the
reason, and bulk merges leave it pending and list it.

### Added

#### Skip for now on Dupes and Review

A "Skip for now" button (desktop, phone, and `x` on Dupes) hides a pair or hold
for the session and leaves it out of every bulk action: Merge selected, Merge
everything matching (sent as `exclude_ids`, honoured by bulk-count, bulk-link
and bulk-reject) and the Review lane's Approve all / Reject all
(`POST /review/bulk` `exclude_ids`). "Show skipped" brings them back. Nothing is
written to the server.
