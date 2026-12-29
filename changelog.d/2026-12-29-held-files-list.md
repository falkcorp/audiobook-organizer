### Added

- The Review page has a section "Not in the library yet". It lists each folder a scan left out and each book that failed the audio check before it is copied in, with the reason, the files, the books it is about, and when it was first seen and last tried. An entry can be hidden, and comes back when the reason changes. Unfinished downloads are counted apart. The Library page's "Pending scan" window links to it. API: `GET /api/v1/library/held`, `POST /api/v1/library/held/:id/dismiss`.

### Changed

- After a restart, a scan still knows which torrents were unfinished when Deluge last answered, and the audio check still waits 30 minutes before it measures a failed file again.
