### Fixed

- Emptying a book's series, narrator, publisher, language, description, ISBN or ASIN now also removes the old value from the tags of its audio files. Before, the file kept it, and a later scan could bring it back. Fields that are empty only because nothing was ever found are left alone in the files.
