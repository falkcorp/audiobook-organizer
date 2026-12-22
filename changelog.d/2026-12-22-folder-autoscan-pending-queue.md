### Changed

- Adding an import path now finds its audiobook files and queues them for
  background processing, the same way a library scan does, instead of reading
  every file's tags and organizing it during the add. The folder shows up in the
  pending scan queue right away and its books appear as the queue is worked
  through. Organizing still only happens when auto-organize is on, and each new
  book is still checked for duplicates. The import path's book count after the
  add is now the number of audio files found, until the queued scan updates it.
- Adding an import path no longer holds a lock on every book in the library
  while it works; it only holds the scan, so other jobs keep running.
