### Changed

- Corrected the comment on the Audiobookshelf library filter that said a check compares its organized count with the library stats' `organized_books`. None does, and the two are not meant to agree (library state against path under the library root, quarantined books excluded against included). A test now pins the difference.
