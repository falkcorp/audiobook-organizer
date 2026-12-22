### Fixed

- Combining split books now checks the main version of the kept book's own
  group. When that main version has lost audio and the combined book is whole,
  the combined book takes its place, and undoing the combine gives it back.
  Before, Audiobookshelf kept showing the broken version.
- A combine now says when Audiobookshelf will not show the combined book, and
  names the version it shows instead, or says that no version could be picked.
