### Changed

- Core's task dispatcher can now run a job that writes books one at a time
  beside a run that is busy with specific books, such as a library scan
  batch. A run whose write set names specific items now holds them as locks
  for its whole life, and a kind may declare a whole-kind write as per item
  (`Effects.PerItem`), promising that every such write happens under that
  item's lock. Such a run no longer waits for the whole scan batch; its items
  wait only for the books the batch holds. A run whose held items are locked
  by someone else waits with the new reason `reflock` instead of blocking the
  dispatcher, and a kind whose `Subjects` function fails is now logged and
  counted (`subjects_error`) instead of silently waiting on everything. No
  books job opts in yet.
