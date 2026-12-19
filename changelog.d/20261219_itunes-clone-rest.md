### Fixed

#### Recover iTunes-only books regardless of library state

The clone preview checks actual files, including books without a version
group. It counts missing files and keeps their original records. Applying a
plan reuses a destination only after both whole-file hashes match. Different
files get separate numbered names. Undo leaves reused files in place.
