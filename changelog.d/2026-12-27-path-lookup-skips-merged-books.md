### Fixed

- Looking up a book by its file path no longer returns a book that was merged
  away or trashed while another book sits at the same path. The lookup key keeps
  one owner per path, and a merged-away owner counted as live, so a scan could
  treat the old copy as the book at that path. A merged-away book no longer
  holds the key against a current one, and the lookup now prefers a current book
  even where the stored key is stale or missing, so existing keys need no
  rebuild.
