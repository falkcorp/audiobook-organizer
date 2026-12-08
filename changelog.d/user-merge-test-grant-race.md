### Fixed

- A user-merge test no longer swaps the process's merge-grant store while the
  merge run it started is already reading it (a data race the race detector
  caught once the tasks flip started runs immediately). Test-only change.
