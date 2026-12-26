### Fixed

- CI's own `git fetch` steps try up to four times, so one dropped connection to
  GitHub no longer fails a test shard before it runs a test.
