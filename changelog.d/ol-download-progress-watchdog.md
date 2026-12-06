### Fixed

#### Open Library dump download no longer cancelled by the stuck-op watchdog

`openlibrary.download` reported progress only between dump types, so the
registry watchdog ("no progress for 5m") cancelled every full download a few
minutes into the 12.7 GB editions file (prod, 2026-12-06). The orphaned
goroutine still finished editions, but authors and works were never fetched.
The downloader now takes a progress callback and reports bytes downloaded and
bytes verified; the op forwards it every 10 seconds as
"Downloading editions: 3.1 / 12.7 GB (24%)".
