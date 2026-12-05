### Fixed

#### Rollback helper — the bin directory is validated on every install path

`install binary`, `install prev`, `install unit`, `install local-conf` and `install rollback list|check|apply` now validate the bin directory through one shared check, made before the operation acts. Each path has a test that refuses a bad directory and still works with a good one.

The check walks every directory from `/` down to the bin directory: each must be a real directory (a symlink anywhere in the path is refused, not followed), owned by root (or, when the helper is not running as root, by its own uid) and closed to group and others. A root-owned sticky directory such as `/tmp` above the bin directory is allowed only if the next directory below it passes on its own. `make install-rollback-helpers` runs the same check in its dry run and when applying, and installs nothing when it refuses.

#### Rollback helper tests — nothing is written outside the test's temp root

The install tests configured a system binary path, so on a machine where that directory is writable they created helper files there and concurrent runs collided on a lock. Every test host now keeps its binary and helper files under its own temp directory, and the test harness refuses to run the helper when a config's `bin` resolves outside that root.
