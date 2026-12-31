### Added

- "Fill missing details from Audible" can replace the cover of books you name (`replace_cover` with `book_ids`), with a preview and a history entry. The old cover file is kept next to the new one, with `.replaced` added to its name.

### Fixed

- When that job replaces a wrong ASIN, a cover that is the wrong record's picture is now replaced too.
