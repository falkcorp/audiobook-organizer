### Fixed

- A library scan no longer imports a second copy of a book the library lists. The files stay where they are, and no hidden version is created for them. Until now only some exact copies were recognised, and the ones that were left out were counted as saved.
- A file without a part number that lies beside a book's files is not added to it when another listed book has the same audio. A part the book lacks is still added.

### Added

- New files are held back, counted in the scan's summary and named in the log when only a hidden or a trashed book has their audio, when four in five files of a new book are copies of a listed one, or when a single file has the title and length of a listed book and no other author or narrator. Importing such files by hand adds them as a book of their own. Moved files are still recognised.
