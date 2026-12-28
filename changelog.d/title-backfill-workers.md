### Changed

#### Stripping chapter prefixes from titles runs on several cores

"Strip chapter prefixes from book titles" retitled books one at a time. It now
handles up to eight at once, each under its own book lock.
