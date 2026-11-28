### Fixed

#### Rollback helper — the bin directory is validated on every install path

`install binary`, `install prev`, `install unit`, `install local-conf` and `install rollback list|check|apply` now validate the bin directory through one shared check, made before the operation acts. Each path has a test that refuses a bad directory and still works with a good one.

#### Rollback helper tests — nothing is written outside the test's temp root

The install tests configured a system binary path, so on a machine where that directory is writable they created helper files there and concurrent runs collided on a lock. Every test host now keeps its binary and helper files under its own temp directory, and the test harness refuses to run the helper when a config's `bin` resolves outside that root.
