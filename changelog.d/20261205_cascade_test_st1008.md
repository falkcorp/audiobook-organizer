### Fixed

- Lint: the executor cascade test helper returns its error results last, so staticcheck ST1008 passes on main again.
- Tests: the task routes repeat-cancel cell waits for the first cancel to finish before cancelling again, so it no longer races under `-race`.
