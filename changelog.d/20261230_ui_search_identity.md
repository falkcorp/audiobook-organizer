### Fixed

- Bulk apply takes candidates found by a book's own search (the search dialog with
  nothing typed). They were refused as `identity_stale` because the search saved them
  without the title and author it had looked for.
- Refreshing a book's search from the dialog when no provider finds anything keeps the
  candidates an earlier background fetch had found. It used to clear them.
