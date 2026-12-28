### Fixed

- A library scan no longer replaces a book's total size with the size of its folder's listing, a few bytes. It happened to books stored under their folder when the folder was read as one item. The total length is kept the same way.
- When several books sit at one path, a scan now reads and updates the visible one, and new files go to it. It used to take whichever book the path lookup named, often a hidden copy.
- A scan leaves books alone that were merged into another book, as it does trashed ones: it writes nothing to them, gives them no files and does not import their files again.
- One organize run no longer makes two library copies of a book it was given twice, or of a book another run has just copied.
- New files beside a hidden version stay without a record when a visible book is stored at their path. They used to go to the hidden one, where nobody would have seen them.
- A scan that re-reads a changed file no longer replaces the narrator, publisher, language or ASIN a book has with what the file says. It fills them when they are missing or a stand-in like "unknown", as it already did for title, author and series. It used to undo corrections and gave dramatized editions the publisher and ASIN of the plain recording.
- A scan no longer marks a book the library has as "suspicious" because its audio is under the minimum size. The mark takes a book out of Audiobookshelf, short works included. Only a file that is new to the library gets it.
- A scan no longer gives a book the size and length of another file when the book's stored path names a file it does not hold. A measured length also stays when the file is unchanged; a rescan used to put the tag reader's estimate over it.
