### Changed

- F9-03 prep: the 20 one-line re-export files that F9-02/04/05 left at the old
  `web/src/` paths of code that moved into `@mediacore/shell`, `@mediacore/ui-kit`,
  `@mediacore/api-client` and `modules/books/activity/` are deleted, and their
  ~100 importers import from the package or the books path directly. The
  `ConfigurableTable` wrapper stays (it adds ABO's storage-key prefix).
