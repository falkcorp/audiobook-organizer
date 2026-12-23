### Fixed

- Shutdown now waits for each operation's final progress and log write before
  the database closes. A write slower than two seconds could previously still
  be in flight when the store closed.
