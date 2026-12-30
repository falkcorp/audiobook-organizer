### Added

- **AI apps can read your history, mark books, and make playlists.** The MCP endpoint (still off by default) gains `browse`, `my_reading`, `list_playlists`, `get_playlist`, `mark_books`, `save_playlist` and `change_playlist_books`. They act only on the signed-in person's own marks and playlists.
- **Say when you finished a book.** The status menu on a book's page takes a "Finished on" date, which also corrects the date of a book already finished (`finished_on` on `PATCH /api/v1/audiobooks/:id/status`).

### Fixed

- A new or changed smart playlist is worked out when it is saved. Audiobookshelf apps showed it empty until someone opened it on the web.
- Adding a book that does not exist, or that is hidden from you, to a playlist is now refused.
