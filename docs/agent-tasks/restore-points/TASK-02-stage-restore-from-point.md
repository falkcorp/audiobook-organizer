<!-- file: docs/agent-tasks/restore-points/TASK-02-stage-restore-from-point.md -->
<!-- guid: 1e4aa0e5-0e04-4985-a051-151cae9c17d2 -->

# TASK-02: stage an online restore from a restore point

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Topic:** `restore-points-stage`
**Depends on:** TASK-01 merged.

## What exists (verify)

`backup.Svc.StageRestore` (`core/backup/stage.go`) verifies an archive, extracts it to a
staging checkpoint, checks compat and secrets, writes a restore intent, and the restart
swaps it in (`core/kernel/swap.go`). Undo of an applied restore keeps `previous/`.

## Build

1. `StageRestoreFromPoint(ctx, name, o RestoreOptions)`: same intent journal, compat check,
   secrets check, audit rows and undo as an archive restore, but the staged store is a
   hard-link copy of the point's `db/` (no extraction, no decompression).
2. Refuse a point taken by a different binary version or schema level, with the same
   messages `compat` gives archives.
3. Preview (`PreviewRestoreFromPoint`): point time, run id, and the journal seq gap, so
   TASK-04 can list the runs that wrote after the point.
4. A task definition beside `StageRestoreTask` (`core/backup/tasks.go`) and a core route
   beside the archive restore route in `core/internal/backuphttp/routes.go`, admin only.
5. The restore restarts the server through the existing restart request (the owner has a
   standing OK to restart prod).

## Tests

Stage, restart swap and undo on a temp store; compat refusal; the staged copy shares
inodes with the point (no full copy). `go test ./core/backup/ ./core/kernel/ -race`,
`make -C core ci-gates`.

## Done when

Tests pass, `changelog.d/` fragment, row checked off in `HANDOFF.md`.
