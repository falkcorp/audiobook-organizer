### Added

- `POST /audiobooks/:id/apply-metadata` takes `book_row_only`: the apply writes
  only the book and its credits, so undoing it takes everything back. A normal
  apply also titles and numbers tracks, which undo does not restore.
