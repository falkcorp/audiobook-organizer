### Removed

#### R3: books' legacy migration steps 1..66 are gone

- Books' 66 HEAD-style migration steps (`internal/books/store/migrations.go`)
  are deleted. The R3 upgrade floor already refuses any store that has not
  applied them, and a fresh install records them applied.
- Core storage drops `storage.LegacyMigration` and `Spec.Legacy`. An owner
  with an `UpgradeFloor` may now register its steps from `Floor.Version+1`;
  a fresh install records the versions through the floor as applied
  (`storage.FloorStepName`).
- Books' upgrade floor moves into `store.BooksSpec`, so every opener of a
  books store applies it, standalone opens included.
- Store-package tests that wrote HEAD-shaped rows before the first core open
  now install the store first; `rewindToR0` became `rewindToFloor`.
