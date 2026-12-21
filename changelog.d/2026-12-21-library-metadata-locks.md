### Changed

- **Library, metadata and author jobs lock one book at a time instead of
  waiting for the whole library.** Organize, write-back, batch save, transcode,
  reconcile, metadata upgrade, AI parse, purge, the iTunes clone, the metafetch
  backfills and the author merge and reclassify jobs now lock each book (with
  its other versions) just before they change it, and read it again under the
  lock. They run beside a library scan and beside each other, and wait only
  when they reach a book someone else is working on. A manual import and an
  operation revert still run alone.
