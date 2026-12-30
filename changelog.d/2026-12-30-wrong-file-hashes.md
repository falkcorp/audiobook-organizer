### Added

- "Fix wrong file checksums" on the Repairs page (`maintenance.wrong-file-hashes`).
  An old import saved the checksum of only a file's first megabyte, so exact
  copies of that file were not found. The trial reads the suspect files and
  lists those whose saved checksum is wrong in a known way; applying saves the
  right one, and the apply can be undone. Files whose content has changed since
  are listed but left for the scan. No audio file is changed.

### Fixed

- Writing tags into a file, or converting it, now saves the new checksum and size
  on every record that names the file. Before, when two books listed the same
  file only one record was updated, and the other kept the checksum of the old
  bytes for good.
