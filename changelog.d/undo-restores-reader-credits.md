### Fixed

- Undoing a metadata apply that set the reader now also puts the reader credits
  back. The text was restored but the credit stayed, so the book page and
  Audiobookshelf kept showing the undone reader. Credits changed since are left
  alone, and the undo says so (`narrator_credits_left`), as it does for applies
  made before the credits were recorded.
