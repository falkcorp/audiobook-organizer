### Added

#### Books' write batches can stage derived-index marks (F7-09 R18, dark)

- Core's index engine expects `index.MarkDirty` and `storage.Derived.Touch` to be
  staged inside the entity's own write batch, so a mark commits if and only if
  the write does; HEAD indexes asynchronously after commit. Books' core-backend
  `GatedDB` now takes an `IndexStager` (`SetIndexStager`): every committing
  `GatedBatch` (and every direct `Set`/`Delete`/`DeleteRange`) shows it the
  writes it staged, once, and the stager stages its marks into the same core
  batch before it commits. A stager error fails the commit whole; a discarded
  batch never reaches the stager. Nothing installs a stager yet, so production
  behaviour is unchanged until the F7-09 flip wires one
  (`internal/books/store/index_stage.go`).
