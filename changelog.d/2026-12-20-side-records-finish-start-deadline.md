### Fixed

- The level-5 side-records upgrade (18i) now keeps systemd's start deadline
  alive while it converts the imported v1 per-book results and rebuilds the
  rows-by-subject index. On a prod copy that pass took ~17 minutes after a
  single start extension, so prod's systemd would have killed the boot part way
  through, with the store already at level 5. Each committed page of results,
  and every 1,000 rows the rebuild reads, now asks for more start time.
