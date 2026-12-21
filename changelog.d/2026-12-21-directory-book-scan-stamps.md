### Fixed

- **Scan: two-file folders stop being queued on every scan.** A folder grouped
  as one directory book (two files, or any folder whose files share an album tag
  without a numbered naming pattern) took a path with no scan-cache write-back,
  so its files were never stamped and every discovery queued the folder again.
  The book and each of its files are now stamped after processing.
- **Scan: re-stamping an unchanged file is a no-op.** A file already stamped with
  the same mtime and size is no longer rewritten (a rescan of a multi-file book
  wrote ~45k stamps for ~4.9k new entries on 2026-12-21).
