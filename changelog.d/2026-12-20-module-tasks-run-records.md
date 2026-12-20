### Fixed

- Core's per-module task client (`Deps.Tasks`) now forwards the run row
  readers (`Rows`, `Row`, `Checkpoint`, `Checkpoints`, `RowsBySubject`). It
  forwarded none of them, so every books read of per-book results found no
  reader and answered empty without an error. Today that hid the imported v1
  fetch results; after the level-5 side-records step it would have emptied the
  metadata review screen entirely (found by the 18j prod-copy rehearsal).
