### Changed

- The Library page has one "Import" button in place of "Import Files", "Import
  Folder" and "Manual import". It imports every book found at a file or folder on
  the server, or takes that path as one book, with a choice to organize it. The
  old dialog's list of several picked files is gone: import their folder instead.

### Added

- Each finished download in the Deluge list (Settings) has an "Import" button that
  opens the import dialog on it. `GET /api/v1/deluge/torrents` rows carry
  `content_path`, the download's path as the server sees it.
