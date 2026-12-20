### Added

- Core keeps an index of task-run rows by the book (or other item) they are about, so "the latest fetch result for each book" can be read without opening every past fetch run. Books switches to it once the store's index is complete, which the side-records conversion (18i) does; until then it reads the runs as before.
