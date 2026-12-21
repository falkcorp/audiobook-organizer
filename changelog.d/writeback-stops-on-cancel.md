### Fixed

- Cancelling a run that writes tags now stops it between files. The series
  cleanup on 2026-12-21 was cancelled mid-book and kept tagging a 1,626-file
  folder for half an hour, until the service was restarted (592 files got a
  wrong series tag). A book cut off this way is reported as failed, not
  written.
- The series name cleanup no longer renames or merges a series whose book is
  really several books in one row (longer than 72 hours, or titled with its
  author's name, like the "David Weber" row filed as "Safehold 04"); it is
  flagged for review instead.
