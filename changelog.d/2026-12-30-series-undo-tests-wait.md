### Changed

- **The series undo tests no longer fail now and then.** They deleted a series before the in-memory index had finished loading, which the store refuses since it counts a series' books first. They now wait for the index.
