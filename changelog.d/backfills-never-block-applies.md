### Fixed

- The metafetch library backfills (ASIN, description, genre, explicit) no longer hold every other book-writing job in the queue while they run. They declared whole-table writes, so core's dispatcher deferred applies, merges and edits for the hours a backfill walks the library (an ASIN backfill blocked Review-page applies on 2026-12-16). Their dispatch write set is now only their own claim (`books/metafetch_backfill`): they still run one at a time, and each book write still goes through the per-book lock.
