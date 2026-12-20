### Fixed

- A book whose folder holds one whole-book file twice under two different
  names (same size and runtime, retagged so the hashes differ) is no longer
  counted twice. "The Long Way Home" read 15h 4m instead of 7h 32m because
  of this, and the dedup queue treated it as a different recording. Two
  same-folder rows count as one file when they have the same size, the same
  measured runtime of an hour or more, and no differing track numbers;
  shorter equal chapters and numbered parts are never merged this way. The
  dedup runtime checks now count the same rows as the stored book length.
