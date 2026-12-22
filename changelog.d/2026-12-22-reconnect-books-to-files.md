### Fixed

- A scanned file that moved and names its book by its embedded organizer ID now takes the book's file record along. Until now only the book's path moved, and the record kept naming the old place, so the book read as having no audio.
- A second copy of a book's file no longer pulls the book to whichever copy was scanned last. The book stays at its own file and the copy is reported as skipped.
- "Repoint missing book files to the audio in their folder" also reconnects a book whose only file record is dead while its audio sits at the book's own path, which the organizer left behind until 2026-09-05. A file any other book has a record of, trashed books included, is left for review.
