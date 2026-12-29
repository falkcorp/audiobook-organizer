### Added

- The details list of "Fix junk titles" can now set a book's series, with its number, and its narrators. Before, it could only empty them. It can also lock a field it empties, so that a later scan doesn't fill it again.

### Fixed

- A series that a details list takes a book out of is now kept when it is empty, so that the change can be undone. Before, the series cleanup could delete it once it was empty, and undoing the list then failed for that book.
