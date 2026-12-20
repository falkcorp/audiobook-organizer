<!-- file: docs/agent-tasks/restore-points/TASK-01-core-restore-points.md -->
<!-- guid: f8270707-a560-4d4f-9ffe-8a8ad9f7f430 -->

# TASK-01: core restore points (take, release, list, retention, guard)

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Topic:** `restore-points-core`

Read [README.md](README.md) first (design and holes).

## What exists (verify)

- `storage.Admin.Checkpoint(ctx, dir)` (`core/storage/admin.go`): flushed, hard-linked,
  read-only-verified copy; used by `core/backup/create.go` for archives.
- The checkpoint area and records (`core/storage/checkpoint.go`, `checkpoints.go`,
  `checkpoint_sweep.go`): pre-migration checkpoints with statuses, `DeleteAfter`, a
  sweep, and `storage restore-offline --checkpoint <name>`.
- `module.Deps.Backup` (`core/module/deps.go`) is `backup.Ensurer`; after PR #5487 it has
  no caller.

## Build

1. A restore-point record kind in the checkpoint area (reuse the record/sweep machinery;
   do not invent a second directory). Fields: name, run id, reason, taken at, status
   (`held`, `released`, `pinned`), delete-after, journal seq (as `Checkpoint.JournalSeq`).
   The sweep must never delete a pre-migration checkpoint that is a store's rollback, and
   restore-offline must accept a restore point by name.
2. `backup.RestorePoints` interface on core backup's Svc:
   `Take(ctx, runID, reason) (Point, error)`, `Release(ctx, name) error`,
   `Pin(ctx, name, d time.Duration) error`, `List(ctx) ([]Point, error)`.
3. Retention: keep at most 5 unpinned points, released ones go at once, held ones expire
   after 48h. Pinned ones expire after their pin.
4. Free-space guard: `Take` returns `ErrRestorePointSpace` (with numbers) when the DB
   filesystem has less than 2x the live store's size free. Reuse `core/backup/space.go`.
5. `Take` must **not** take the archive/restore resource lock (check `core/backup` for the
   lock that produced "another backup or restore task holds the backup resource"). It may
   run while an archive is being written.
6. Replace `module.Deps.Backup backup.Ensurer` with `RestorePoints`; delete `Ensure` if
   nothing else calls it (`make lint-deadcode-ratchet`).
7. Metrics: points held, bytes pinned (best effort: size of files not shared with the live
   store).

## Tests

Take/release/pin/list; retention caps; guard refuses; Take works while an archive holds
the lock; sweep keeps a pre-migration rollback; restore-offline accepts a point by name.
`go test ./core/backup/ ./core/storage/ -race`, `make -C core ci-gates`.

## Done when

Tests pass, `changelog.d/` fragment, row checked off in `HANDOFF.md`.
