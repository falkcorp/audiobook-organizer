### Fixed

- Undoing a combine still works after a dead file record of the kept book was
  removed (its file is not on disk and the record is under no other book). Before,
  cleaning up such a record quietly ended the undo. A record moved to
  another book, or whose file still exists, refuses the undo as before.
