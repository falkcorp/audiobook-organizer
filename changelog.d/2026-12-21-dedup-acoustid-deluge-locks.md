### Changed

- The duplicate, AcoustID and Deluge jobs now lock only the books they are
  working on (one merge, file or book at a time, with a merge's version-group
  members) instead of claiming every book for their whole run. Each one
  re-reads its book under that lock before writing, so it can no longer write
  back a stale copy of a book another job just changed, and a book or file
  deleted in the meantime is skipped and counted, not reported as a failure.
  The whole-library AcoustID fingerprint reset still claims every book.
