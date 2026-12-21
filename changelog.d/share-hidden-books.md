### Added

- The library owner can share a hidden or explicit book with chosen users
  (`share_with` / `unshare_with` on `POST /api/v1/audiobooks/audience`). Each
  share widens only that user's view, on the web app and the Audiobookshelf
  API alike: lists, counts, search, filters, authors and series. Users with
  no shares keep sharing the three existing views.
