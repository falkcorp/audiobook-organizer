### Fixed

- `GET /api/v1/audiobooks?show_quarantined=true` reported the primary-book count as `count` while listing every live book, so `count` fell below the number of items (41,743 against 56,729 when measured) and a client paging up to `count` stopped early. The list now counts with the same filters it pages with.
