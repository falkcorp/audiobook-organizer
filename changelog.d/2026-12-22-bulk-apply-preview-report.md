### Added

#### Read the bulk-apply dry run book by book

`GET /api/v1/operations/:id/results` now answers for a "Preview Bulk Metadata
Apply" run. It serves the row of each book (match, gate verdict, field changes,
rename) with counts by verdict and by reason, and takes `verdict`, `reason`,
`only_refusal`, `limit` and `offset`. Until now the rows were saved but nothing
could read them. Books hidden from the caller are left out.

Each blocked row also lists every reason that holds it back, not only the first.
`only_refusal` counts the books that a single reason blocks.
