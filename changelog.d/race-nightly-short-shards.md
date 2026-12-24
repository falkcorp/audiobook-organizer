### Fixed

- The nightly race-detector run on the Macs runs its short test suites again.
  Its shard list was out of date, so those jobs stopped at a memory check
  before the first test. The list now has to match the one CI uses, and the
  morning check counts all of the run's jobs.
