### Fixed

#### iTunes-only books with a vanished library twin are now cloned into the library

"Clone iTunes-only books into the library" skipped a book as already in the
library when another book matched it and that book's file row was not flagged
missing, even when the file was gone from disk. Those books' only real copy is
the iTunes file. The check now looks at the disk, so they are cloned.
