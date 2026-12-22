### Fixed

- Automatic organizing finds a book of several files again when a later scan sees it unchanged. The scan hands such a book over under its first file, while the library stores it under its folder, so a book that was held back once (because its length wasn't known yet, for example) was reported as "not in DB" and never organized.
