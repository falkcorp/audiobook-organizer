### Fixed

#### Restored books no longer answer 404 because of an old merge redirect

A book restored from the trash as "imported" kept its merge redirect even when the surviving book was gone, and nothing removed the redirect once the book became "organized". A redirect that leads nowhere is now removed on every restore. `books.maintenance.repair-library-state` removes a leftover redirect when it makes a book visible in Audiobookshelf, and `backfill-sync-ids` now clears broken redirects of listed books, which it used to report as failures. (#5727)
