### Changed

- F5-18 tasks flip (step 4a): the 8 boot backfills and index ensures that
  startup used to enqueue (external IDs, movement atoms, malformed M4B remux
  and transcode, opchange and book-at-path indexes, file-hash index repair,
  activity filter index) now start from core's scheduler on boot, with the
  same skip checks and params. The AcoustID boot backfill fires from its
  schedule when `maintenance.acoustid_backfill` is on.
