### Fixed

#### A folder can no longer be recorded as a book's audio file

Three writers could still store a folder in a file record, which nothing can
play: `POST /audiobooks/:id/relocate` accepted any existing path as a file's new
path, combining a folder book that has no file records recorded the folder
itself, and `relink-missing-to-itunes` gave every file record of a book the
matched album folder. The first now answers 400, the second refuses before
anything is written, and the third skips the book (it also skips a book with
several file records when the match is one file).

`maintenance.repoint-book-file-rows` now accepts a row whose stored path is a
folder, so rows left that way by an April 2026 path repair can be pointed at
their real file. The size and ownership checks on the new path are unchanged.
