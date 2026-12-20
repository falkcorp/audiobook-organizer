### Changed

- Merging duplicates from the review queue no longer waits for the library
  scan's current batch to finish. Each merge now locks only the books it
  merges (and their other versions), so merges run while the scan works
  through its backlog, and only a merge of a book the scan is reading at that
  moment waits for it.
