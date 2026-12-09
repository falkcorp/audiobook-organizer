### Fixed

- `storage restore-offline --archive` reads the archives `core.backup.create` writes (mediacore-backup/1). Books had kept HEAD's legacy-only extractor, which replaced core's and refused every new-format archive; it now uses core's, which reads both formats. HEAD's extractor and its tests are deleted.
