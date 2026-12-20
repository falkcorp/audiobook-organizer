### Changed

- The credits backfill no longer waits for a gap between the library scan's
  folder batches before it can start. It now starts while a batch runs; a
  live apply then pauses the scan's batches until its writes are done (the
  backfill plans across the whole library, so it needs the scan quiet), and
  the scan picks up where it left off afterwards. A dry run never pauses the
  scan.
