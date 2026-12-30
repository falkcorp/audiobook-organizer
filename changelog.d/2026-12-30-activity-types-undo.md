### Added

- Undo after merging authors, on the merge message, in the operations bell and on the job's lines in the Activity page. Reclassifying an author, renaming a series and applying an AI author scan can be undone from the bell and the Activity page too.

### Fixed

- The Activity page's Type filter found nothing, because it listed event names the server never writes. It now lists the real ones, with readable names, and the action tags of jobs work again.
- The bell's Review button after a metadata search is back once the page has reloaded the job.
- The Authors page said "Merged" before the merge had run. It now waits, and says why when the merge fails.
- Bulk metadata search no longer shows a slow answer for one book under the next, and a late "No Match" refreshes the list.
- Transcode progress no longer reaches the end after a few seconds.
- Applying metadata to a book that doesn't exist answers 404 instead of 500.
