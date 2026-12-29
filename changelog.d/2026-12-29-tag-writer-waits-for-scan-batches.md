### Fixed

- "Write pending metadata" now waits for the whole library scan, not only for its first part. It stops when a scan, a folder scan or an import is running or waiting, and picks up again afterwards. While it writes, scans and their folder batches stay queued until it has stopped.
