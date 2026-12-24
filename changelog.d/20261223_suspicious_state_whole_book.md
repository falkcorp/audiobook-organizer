### Fixed

- A library scan no longer marks a whole book "suspicious" (which hides it from
  Audiobookshelf) because it was handed one small chapter of it. A book that got
  the mark while its files were still arriving loses it on the next scan that
  reads it.
