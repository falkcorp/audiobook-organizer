### Changed

- Library scans and folder imports now lock each book they write, including a book they are about to create, before writing it. Jobs that fetch metadata candidates or tidy files for other books no longer wait for a scan to finish, and a scan no longer writes a book's cached search results or identification records while another job is working on that book.
- The automatic organize that runs after a scan now locks each book (and its other versions, and the new organized copy) the same way Organize Library does. A book another job is busy with is skipped and organized next time.
- The automatic quarantine of unreadable files at the end of an import waits briefly for each book's lock and leaves a busy book for the next scan.
- A scan now waits for whole-library index rebuilds and cache sweeps instead of running beside them.
