### Added

- **A live book can take its own file's record back from a trashed copy.** The "Move file
  records to another book" job accepts `trashed_source: true` when the live book points at
  exactly that file and has no working record. `put_back_track` undoes it. The copy stays in
  the trash and no audio file is touched.
