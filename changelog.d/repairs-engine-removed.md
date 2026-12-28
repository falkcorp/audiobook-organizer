### Removed

- **The old repairs engine is gone.** Trials and applies of the repair fixers have
  run as task kinds since jobs moved to core; `repairs.RunPlan`, `RunApply`, their
  checkpoints and their scan stand-down were only reached by tests. The fixers'
  tests now run on the task kinds (`internal/testutil/repairrun`).
- The metric `fixer_duration_seconds`, which nothing has filled since then. The
  "Fixer duration" panel reads `ops_run_duration_seconds` instead.

### Fixed

- **A long repair keeps the library scan paused.** A row that wrote for more than
  five minutes without a progress report lost its hold on library scans, and the
  run was stopped. Every write now renews the hold.
- **A repair cut off by a restart recognizes its own work.** The metadata copy
  between versions wrote the change but not its undo record when the server
  stopped in between, and the resumed run then skipped the row as changed. It now
  writes the missing undo record.
- **A stopped repair no longer reports "applied" with a step missing.** When a run
  was stopped just as it handed "primary version" to another copy, the row was
  marked done without its undo note. It now stays open and is finished next time.
