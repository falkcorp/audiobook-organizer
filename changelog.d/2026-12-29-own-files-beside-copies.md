### Fixed

- A scan reads a book's own changed files again when an extra copy that no book
  records lies beside them. Until now the copy was held back and the whole
  folder skipped with it, so the book's recorded size, hash and tags stayed old
  and its rescan flag never cleared (#5986).
