### Added

#### Recovery after a large write failure

Write runs pin their database restore point for seven days when at least
10 items and 20% of attempts fail, or a run errors after writing. Adjust
`modules.books.restore_points.fail_min` and `modules.books.restore_points.fail_ratio`
to change the thresholds. Administrators can preview other affected runs
and confirm a restore by run ID. Unresolved file reversals block staging.
