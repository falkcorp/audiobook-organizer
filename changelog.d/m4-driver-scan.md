### Fixed

- The tasks cutover is much faster on a big library. For every job row it
  read two other rows to find the job the row belongs to, tens of millions of
  single reads on a large store; it now reads the list of jobs once, at the
  start, and looks each row up in memory. The upgrade is downtime, so this
  shortens the outage.
