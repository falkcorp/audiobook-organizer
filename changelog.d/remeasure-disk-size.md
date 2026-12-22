### Fixed

- **A wrong stored file size no longer spoils a freshly read length.** `duration-backfill`
  judged a length it had just read from the file against the size stored on the record. When
  that size belonged to another file, a right length (23,768 s) was taken for milliseconds and
  divided by 1,000. A fresh length is now judged against the file's own size.
