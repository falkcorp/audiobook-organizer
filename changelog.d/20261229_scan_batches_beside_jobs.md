### Fixed

- **A library scan and a clean-up job can no longer leave a book without its
  series.** A series is now only deleted when no book is in it at that very
  moment. Before, a scan could put a new book into a series just after a clean-up
  had counted it as empty. (#6023)
- **Repairs that pick a free file path, or remove narrators no book uses, now
  pause the whole library scan**, including the part that reads folders and adds
  books, and stop a running manual import, which starts over afterwards and skips
  what it already imported. Other jobs still run beside a scan and lock only the books they touch.
  (#6023)
