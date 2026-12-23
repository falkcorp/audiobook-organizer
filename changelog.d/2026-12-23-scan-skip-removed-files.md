### Fixed

- Library scans no longer add an audio file back to a book after its record was removed
  on purpose. `books.maintenance.dedupe-book-file-rows` remembers each removed record's
  file while it stays on disk, and a restore forgets it again. `skip_paths` and
  `unskip_paths` add files to that list or take them off by hand.
