### Fixed

- New and changed files found by a library scan are processed again. Every
  "Process pending scan folders" run had failed since 2026-12-18 because its
  write was refused before it started, so 36,000 queued folders were never
  read and the same folders were queued again by every scan.
