### Fixed

#### Move book_file rows: a single-file book can take back its own file

`maintenance.move-book-file-rows` refused every file whose name has no track
number, so a single-file book could not get its record back from a row that
held several books. It now accepts such a file when the target book's own path
is that file and none of the target's records is present. The record becomes
track 1. The target's missing records are kept and named in a warning.
