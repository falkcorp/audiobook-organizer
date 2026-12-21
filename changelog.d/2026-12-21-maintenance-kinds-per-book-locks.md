### Changed

- 53 of the 77 maintenance jobs now lock only the books they are working on,
  one book (or one version group) at a time, instead of the whole library. They
  run alongside the library scan and other jobs, and wait only when another job
  holds the same book. Each job re-reads the book after taking the lock and
  skips a book that was deleted meanwhile. The other 24 maintenance jobs still
  lock the whole library and stay listed in the book-lock guard.
