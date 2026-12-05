### Changed

#### `internal/books/cutover` - the verdict sweep is partitioned by principal

`TestRegisteredHarness_EveryVerdictIsR0sOrNamed` was one top-level test of about 805 s under `-race`, which the CI fixture planner's hash slicing could not divide. The auth-on half is now one top-level test per principal family (`_Sessions`, `_AdminKeys`, `_EditorKeys`, `_ViewerAndCustomKeys`, `_FpWorkerKeysAndAnonymous`) over the one shared recorded table, and the auth-off half is `_AuthOff`. `TestRegisteredHarness_VerdictPartitionsCoverEveryPrincipal` fails by name on a principal no partition owns, one two partitions own, or a partition that owns none. `TestVerdictRows_SweepIsSplitBeforeTheTableGrows`, which only enforced this ordering, is deleted. Test-only; no behaviour change.
