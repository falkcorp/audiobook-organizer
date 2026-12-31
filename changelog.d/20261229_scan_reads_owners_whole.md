### Fixed

- A scan no longer refuses the same folders again and again because a book there
  has more files than the folder shows, holds two formats, has a record of a file
  that is gone, or shares its files with another entry. The book that owns the
  files is read with all its files, once per scan, so its rescan mark clears and
  changed tags are seen. Nothing is moved, merged or removed. New files beside
  such a book, and books that cannot be read this way, are listed under "Not in the
  library yet" (issue 5920).
