### Fixed

#### Folder picker parity over core's library browse (F7-09 flip, stage 5b, R33)

- Core's `GET /api/core/v1/library/browse` lists the regular files of a
  directory on request (`files=true`), with `size` and `mod_time`, through the
  same guarded root view and under the same operator requirement; links are
  never listed. A listed directory holding one of the app's exclusion markers
  (`app.Options.LibraryExclusionMarkers`; books declares `.jabexclude`) is
  `excluded: true`, and a listing carries the root's `disk` block (readable,
  writable, and total/free bytes from `Root.Usage`). The OpenAPI document and
  the generated api client are regenerated.
- The SPA picker asks for files when it shows them, so the "Import Audiobook
  File" dialog lists and picks files again, marks excluded folders (offering
  "Include in scan") and shows the disk chips. The six `test.fixme` e2e cases
  pass. `roots.ExcludedAmong`, kept for a books route this replaces, is
  deleted.
- `TestBootCrashMatrix_ABOFlipCoversEveryWriter` and the `tasks-run-write`
  cell no longer retry up to 40 boots hoping the executor's run write lands
  before the readiness record: the new `crashmatrix.Injector.HoldReadyUntil`
  (over `bootseamtest.Recorder.Written`) holds the record until the write is
  made, so one boot always reaches `tasks.run.write`. `KillAtWithin` is
  deleted.
