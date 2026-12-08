### Fixed

- Under the tasks flip, a metadata, author or dedup apply that holds the library
  scan down now renews its hold whenever it checks or renews it, as it did before
  the flip. Before, those calls only read the run's context, so a long stretch
  with no write or progress report lost the hold after one lease (5 minutes) and
  the run was canceled.
