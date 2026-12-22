### Fixed

- A library scan no longer turns an unlisted file in the iTunes-managed tree (`books/itunes/**`) into a new book, or links it as a version of a book with the same content. A scan enters that tree to re-read a known book and walks its whole folder, so a record a repair removed because its file held another book's audio (`dedupe-book-file-rows` with `wrong_file`) came back as a book of its own. Books already there are still rescanned, and an enabled import path covering the file still imports it. Each file left out is listed in the scan's log with the reason.
