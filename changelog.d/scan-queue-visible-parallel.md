### Fixed

- The operations bell shows the running "Process pending scan folders" batch.
  Every batch after the first is started by the one before it, and the bell
  hid any run with a parent, so it counted the batch but never listed it.
- A scan-queue batch's progress bar counts files done out of the files in the
  batch instead of sitting at 0 while a sub-step's count changed.
- The 15-minute timer no longer queues a second scan-queue chain while one is
  already draining.

### Changed

- Scan-queue batches process folders in parallel up to the scan worker count
  (`concurrent_scans`) instead of three at a time.
