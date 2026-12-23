### Changed

- Library scans and folder imports now lock each book before writing it, including a book they are about to create. Jobs that work on other books, such as fetching metadata candidates, now run during a scan or import instead of waiting for it to finish. A scan no longer changes a book's cached search results or identification records while another job is working on that same book. A folder import still waits for file cleanup jobs, because it holds the files it imports until it finishes.
- The automatic organize that runs after a scan now locks each book the way Organize Library does: the book, its other versions, and the new organized copy. If another job is busy with a book, it is skipped and organized next time.
- Organize Library also locks a book's other versions and its new organized copy. If a book's versions cannot be read, it is reported as failed rather than as busy.
- At the end of an import, the automatic quarantine of unreadable files waits briefly for each book's lock and checks again before moving it. A book that is busy, or that was read successfully in the meantime, is left alone.
- A scan now waits for whole-library index rebuilds and cache sweeps instead of running at the same time.
