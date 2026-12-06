### Fixed

- `maintenance.dedupe-book-file-rows` repoints each deleted duplicate row's ABS sync file onto the row it keeps before the delete, on both the library-wide sweep and `remove_row_ids`, so a phone app's downloaded or cached track no longer answers 404 (`no_bookfile_row`) after duplicate rows are collapsed. A failed repoint leaves the group intact.

### Changed

- R2 cutover runbook: the production host's precondition status as read on 2026-12-05 (P3, P5 and P6 hold; P6 ran on 2026-12-02); R1-27's owner action recorded as done in the runbook and `STATE.md`. `pending-prod-actions.md`: an exact checklist for row 2b (exact-pending regrowth) and the row 10 decision restated with a recommendation.
