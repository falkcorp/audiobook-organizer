### Fixed

- Library scan queue no longer jams. Each scan batch takes the oldest waiting
  folders, and folders whose files had been touched in the last 6 days (our own
  tag write-backs, or a file dated in the far future) were handed back as "not
  ready" without moving, so every batch picked the same 200 again and the
  other ~380,000 files never got a turn (prod, 2026-12-21: no progress for 9
  hours). Now:
  - the 6-day "recently changed" wait applies only where it was meant to (files
    the scan has already read before), not to folders waiting to be scanned;
  - a folder that really isn't ready (its files changed since it was found) is
    set aside for 10 minutes with an up-to-date file list instead of blocking
    the head of the queue, and a folder whose files are all gone is dropped;
  - a file dated in the future no longer holds its folder back forever;
  - unready folders are checked before the batch loads the scan cache (~70s),
    so a batch of nothing but unready folders costs seconds, not minutes;
  - batches keep chaining while ready folders remain, even after a batch that
    finished none of its own.
