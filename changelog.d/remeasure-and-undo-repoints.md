### Added

- Backfill book durations: `remeasure: true` with `bookIds` reads those books' files again even when a length is stored, so a length an older version read wrong can be corrected. A row whose fingerprint was made over another length is reported and left alone.
- Repoint missing book_file rows: `undo_from_op` with `undo_row_ids` puts rows back as an earlier run found them, if they still point where that run moved them.

### Fixed

- Deduplicate book_file rows: a confirmed duplicate that names a missing file in the iTunes folder can now be removed. While the file exists, the row is still protected.
