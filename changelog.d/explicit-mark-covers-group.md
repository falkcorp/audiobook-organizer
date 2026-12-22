### Fixed

- An explicit mark from Audible now covers every copy of the same book in its
  version group, not just the copy Audible was asked about. Organizing a book
  makes a new copy that readers see, often with no ASIN of its own, so a book
  flagged explicit could still show to other users through that copy. Both a
  metadata apply and the "Update explicit flags from Audible" task now give the
  mark to the group's other copies with the same ASIN, or, when a copy has no
  ASIN, the same title and author. Copies that look like a different book
  (another ASIN, title or author) and flags the owner set by hand are left
  alone. Re-running the task repairs groups flagged before this change, and
  applies made by batch jobs, which leave the group to the task.
- The book list (`GET /api/v1/audiobooks`) now returns `explicit`,
  `explicit_set_by`, `hidden_from_others` and `shared_with`, which the
  single-book response already had.
