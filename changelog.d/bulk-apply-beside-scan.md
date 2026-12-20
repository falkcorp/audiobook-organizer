### Changed

- The bulk metadata apply ("Apply cached metadata") no longer waits for the
  library scan's current batch to finish. It now applies each book under that
  book's own locks (the book and its other versions), so it runs while the
  scan works through its backlog and only a book the scan is reading at that
  moment waits. A book the scan holds past the per-book timeout is left for
  the next apply and counted as "held by the library scan".
