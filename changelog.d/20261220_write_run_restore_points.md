### Added

#### One database restore point per write run

Manual organization, batch metadata apply, bulk tag write-back, duplicate candidate
merges and repairs that change books now request a local database restore point
before writing. Automatic organization shares a point across a scan's batches
and restarts. Runs record the point name and release it on success. If there is
too little disk space, the run logs a warning and continues.
