### Fixed

- Repairs "Merge chapter files into their book" (fragment-consolidation) no longer treats two versions of one book as rival parents. When every parent a chapter fragment matches is in one version group and exactly one of them is the primary (and every other version is the same work by title or ASIN), the primary is the parent and the other versions are listed but never written. Re-decided at apply. On prod 2026-12-16, 2,248 of 2,987 ambiguous rows had this shape (Neil Gaiman's Anansi Boys among them).
