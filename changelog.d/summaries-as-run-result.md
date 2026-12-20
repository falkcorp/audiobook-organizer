### Changed

#### Maintenance summaries now travel with the run

Book-file backfill, file-hash backfill and book aggregate recomputation now return
their summaries in the run result. Book-file backfill includes counts even when
a batch fails. These jobs no longer write separate summary records.
