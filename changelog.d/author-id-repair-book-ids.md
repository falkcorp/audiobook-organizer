### Added

- `author-id-repair` takes `book_ids` (with `skip_duplicates`), so a checked list
  of books can be repaired without applying the rest of the plan. The result
  lists the requested books that had nothing to repair.
