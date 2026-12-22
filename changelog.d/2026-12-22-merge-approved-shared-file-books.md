### Added

#### `maintenance.merge-same-path-dupes` takes an approved list, multi-file books included

The job found duplicates by the book's own path, so it only ever saw single-file
books. Books whose file records name the same set of files were out of its reach.
It now also accepts `groups` (`[{"keep_id": "…", "retire_ids": ["…"]}]`): the list
says which entry to keep, and the job checks, from the records and the disk, that
the kept book names every file the retired ones have. A file only the retired book
names, a file the kept book marks missing, or a path that cannot be read holds the
group. The check runs again with the books locked, right before each merge.
Details the kept book lacks (cover, description, ASIN and so on) are copied from
the retired ones first, with history rows. The report's new last column,
`kept_lacks`, names them; an author or series is only reported.
