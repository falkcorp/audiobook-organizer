### Fixed

- Tasks flip regression: metadata candidate fetch lost every per-book result
  row since the flip (the writes hit the retired `op_result:` claim and were
  logged only as warnings), backfill-file-hashes failed on its first chunk
  journal, and the metadata-upgrade sweep could not save its cursor. Per-run
  results, state blobs and summaries now go to new live books families
  (`taskresult:`, `taskstate:`, `tasksummary:`), reads fall back to legacy
  rows, and a result row that cannot be saved counts as a run error with the
  book left for the next fetch.
