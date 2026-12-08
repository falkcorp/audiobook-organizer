### Fixed

- The tasks cutover keeps the history of very old jobs whose type was written
  in an older style (for example `itunes_sync` or
  `maintenance:fix-file-modes`). It used to set 414 of them aside on a
  production copy. They are now imported under the matching job type, and
  their original type name is kept.
