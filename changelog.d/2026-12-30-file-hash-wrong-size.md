### Changed

- "Fix wrong file checksums" now also corrects a file size that an old import
  saved wrong, together with the checksum or on its own. Before, it skipped those
  files. A file whose size differs and whose checksum fits no known method is
  still left for the scan.
