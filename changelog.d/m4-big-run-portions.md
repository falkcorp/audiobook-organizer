### Fixed

- The tasks cutover no longer fails on a library whose biggest job has
  millions of log lines. It tried to import such a job in one write of about
  700 MB, over the store's 256 MB limit, so the upgrade stopped every time it
  was retried. A job that large is now imported in pieces of about 16 MB, and
  an upgrade interrupted part way through one carries on from where it stopped.
