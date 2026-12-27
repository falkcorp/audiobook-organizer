### Fixed

- A library scan no longer imports loose, numbered files as a book each when
  their names and lengths say they are pieces of one book. They are held back
  and listed.
- An entry with one file or none is no longer filled up when the library
  already lists that book whole elsewhere.
- Two copies of a new book in different folders no longer both come in. They
  are matched by checksum, or by a shared name, author and length, and the
  answer does not depend on which one is read first.
