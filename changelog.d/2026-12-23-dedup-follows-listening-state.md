### Fixed

- The duplicate-books cleanup (`dedup-books`) now carries each listener's
  place in a duplicate over to the copy it keeps: position, progress,
  finished state and bookmarks follow, and an Audiobookshelf app that had the
  duplicate's item cached opens the kept book instead of a missing item.
  Before, all of that stayed on the duplicate, which the trash purge then
  removed. A duplicate whose listening state cannot be moved, or a listened
  chapter-sized duplicate whose place in the kept book is unknown, is now
  kept (and logged), not retired.
- A `dedup-books` run can now be undone (the operation's revert). Every step
  it takes off a duplicate is recorded first, so reverting the run brings the
  duplicate back with its files, external IDs, path, listening state and
  Audiobookshelf item id. Merged duplicates are now held from the trash purge
  while the run can still be undone. The run also no longer interleaves with
  a book merge, combine or revert on the same books.
