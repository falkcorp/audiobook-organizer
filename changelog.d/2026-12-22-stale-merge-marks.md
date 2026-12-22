### Added

- New fixer `maintenance.stale-merge-marks` ("Clear old merged marks on listed books", in the "Fix versions" group). A book that Audiobookshelf lists can still carry a merged-into mark from an old merge, and every job that skips retired books (genre, description and ASIN fills, candidate fetches, dedup) then skips it. The fixer clears the mark when the target is in the trash or gone, or is an unlisted copy in the book's own version group, and the book's audio is on disk at its recorded size. Books with a second listed copy, a target in another version group, less audio than the target, or no playable audio are listed held and never written. The apply changes only `merged_into_book_id` and can be reverted.

### Fixed

- Organizing a book onto a path another book already holds could make that other book the main version of their group while it still carried a mark saying it was merged into the first one. The mark is now removed in the same write and recorded in the run's change list. This is where most of the leftover marks came from.
