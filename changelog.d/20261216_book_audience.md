### Added

#### Hide books from other users, and hide explicit books by default

Books carry two new flags. **Hidden from others** is set by the owner (anyone
who can manage users) and removes the book from every other user's view.
**Explicit** comes from Audible's adult-product flag on the next metadata
refresh, and an owner can set or clear it by hand; an owner's choice sticks
and later Audible refreshes leave it alone.

Who sees what: the owner sees everything. Other users never see hidden books,
and see explicit books only after turning on "Show explicit content" for
themselves, which still never reveals a hidden book. The rule is enforced on
every Audiobookshelf-compatible endpoint (library items, search, series,
authors, narrators, filter data, personalized shelves, collections,
playlists, batch get and single-item routes, which answer 404). The library
caches are kept per audience so one user's view can never leak into
another's.

New routes: `POST /api/v1/audiobooks/audience` (owner; set or reset the flags
on up to 1000 books) and `GET`/`PUT /api/v1/content-preferences` (each
user's own explicit-content switch). Web controls and web-UI filtering follow
in a second PR.

Known lag: the authors, series and filter-data caches can show a newly hidden
book's name for up to five minutes; item lists, search and item routes apply
the change immediately.
