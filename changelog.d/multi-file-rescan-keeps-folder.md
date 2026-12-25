### Fixed

#### A rescan keeps a multi-file book's folder and size

When a scan re-read a book made of several files, it replaced the book's folder
with the path of its first file, and the book's total size and length with that
one file's. The book now keeps its folder and totals. The scan also checks the
files of such a book for replaced audio again, and updates the total when one
was replaced.
