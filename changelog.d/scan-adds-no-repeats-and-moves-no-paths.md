### Fixed

- A library scan no longer adds a second copy of a file to the book that already has it, which made the book play that part twice. A file with the same content, or with the same name, number, disc and length, is not added. A file that only looks like one of the book's is held back and named in the log; importing it by hand adds it. New parts are still added.
- A copy found in the library folder no longer takes over the entry of a book whose own file is still in place elsewhere. If the book's file has really moved, the entry still follows it. A folder that is empty because its drive is not mounted no longer counts as "moved".
- A scan writes nothing to a trashed book at that book's own path, with or without file records. The previous note said so for every trashed book, but a trashed book without file records was still updated. The organize step after a scan leaves trashed books alone too.

### Added

- The summary of a scan says how many files it did not add because their book has them, how many it held back because they look alike, and how many copies of books stored elsewhere it left alone.
