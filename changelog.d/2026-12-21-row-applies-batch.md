### Fixed

- Applying matches one at a time (the phone Apply screen, or the Apply button
  on a review row) now batches. Each tap used to queue its own "Apply Cached
  Metadata" job that never joined the others, because a single-row apply was
  barred from merging into a waiting job; with 70 taps that meant 70 jobs run
  strictly one after another, each re-reading the library's sibling index and
  pausing the scan. Taps made while a job runs now join the one job waiting
  behind it, so a burst of taps becomes at most two jobs, and each book keeps
  its own reviewed pick. One request that names a row pick beside other
  books is still refused at every start route. Jobs from different users no
  longer merge into each other.
