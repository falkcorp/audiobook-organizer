### Fixed

- Undoing a metadata apply restores "no value" for a field that had none, instead
  of an empty text. Two merge jobs fill a reader or cover only when the field has
  no value, so an undone book could never get one from its other copy.
