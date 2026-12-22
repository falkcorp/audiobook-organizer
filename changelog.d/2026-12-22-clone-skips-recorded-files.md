### Fixed

#### `itunes.clone-into-library` no longer makes a second entry for a file another book has

When an identical file already sat at the destination, the clone took it over
without asking whose it was. The "already in the library" check goes by ASIN or
author and title, so a library copy under another title was missed, and the run
created a duplicate entry on the same file. The job now looks up who records that
file, and skips the group as `already_in_library`, naming the book, when one
outside the trash does.
