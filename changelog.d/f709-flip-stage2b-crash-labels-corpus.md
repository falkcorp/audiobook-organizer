### Changed

#### Crash-matrix labels for the task executor's boot writes; R2 corpus cases for M6 (F7-09 flip, stage 2b)

With the tasks and events switches on, the scheduler fires `core.outbox.relay`
on start (Run step 6), and that run's insert, claim and finish can commit
before the readiness record. The executor now runs each `WriteRuns` commit
inside an optional crash-matrix region (`executor.Options.CommitRegion`,
`kernel.LabelTaskRunWrite` = `tasks.run.write`, a no-op in production), the
writer table has a row for it, and the ABO flip matrix breaks it
(`tasks-run-write`). Whether a fire lands before readiness differs between
boots, so the kit gains `crashmatrix.KillAtWithin`, which boots until one
reaches the kill point. Schedule fires are not held back: production
behaviour does not change.

The R2 corpus manifest gains `stage1_quarantines`: stage-1 rows a cutover step
quarantines by its own rule. Its one case is hardcover's `credentials.apiKey`
in the settings blob, which HEAD never sent (its client read
`hardcover_api_token` first) and which M6 quarantines by secret name. The
shaped R2 tests repoint the library root through `core.library.roots` (M6
drains the blob's `root_dir`), the shaped generator's pinned `setting:`
deviation counts the drained blob, and the mid-M3 crash cells boot the tasks
and integrations switches M6 needs.
