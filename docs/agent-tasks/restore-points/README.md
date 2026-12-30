<!-- file: docs/agent-tasks/restore-points/README.md -->
<!-- guid: f61b311c-befe-4da2-b85b-b53780b2970c -->

# Restore points instead of pre-write archives: task index

Owner's ask (2026-12-20): "we are backing up the database way too much, before every
write, make this a transaction type apply where the user can restore the backup if
there's a massive failure, otherwise it saves tons of time and disk usage."

Read [`../HANDOFF.md`](../HANDOFF.md) sections 1 to 5 first (setup, build, rules, PRs).

## What prod did (read-only check, 2026-12-20)

- Every organize pass called core backup's `Ensure(6h, "pre:books.organize")`. The scan
  organizes after nearly every batch (~11,000 passes a day). The first pass more than 6h
  after the last archive wrote a full **~18 GB archive in ~40 minutes** and held the
  backup lock, so every other organize in that window logged "Auto-backup failed ...
  holds the backup resource" and ran with no backup anyway.
- 10 archives x 18 GB = 189 GB in `<library>/.backups` in one week; half from organize,
  half from the daily schedule (the daily one feeds the off-host copy to U1 and **stays**).
- **Step 0 is done:** PR #5487 removed the pre-organize archive (`autoBackup` in
  `internal/organizer/service.go`). Until these tasks land, organize has no rollback
  newer than the daily archive.

## Design

1. A **restore point** is a hard-linked Pebble checkpoint (`storage.Admin.Checkpoint`,
   `core/storage/admin.go`): seconds to take, ~0 disk at first, grows only as compaction
   rewrites files. It must be on the DB's filesystem, so it lives in the existing
   checkpoint area (`storage.CheckpointRoot`, `.mediacore-checkpoints`).
2. Each **write run** takes one point before its first write and releases it when the run
   ends clean. A run that fails badly keeps it (pinned 7 days) and its result offers
   **"Restore database to before this run"**.
3. Retention: at most 5 points, none older than 48h unless pinned. A free-space guard
   refuses a new point (run continues, logs a warning) when the DB filesystem has less
   than 2x the live store size free.
4. The scan's auto-organize shares **one point per scan run**, never one per batch.

## Holes found in review (each task handles its own)

- **A DB restore does not move files back.** Organize renames files. Restoring only the DB
  would point rows at paths that no longer exist. The run's own
  journal cannot drive the way back: many moves are not journaled, and later runs are undone
  too. So a restore compares the point's database with the live one
  (`PebbleStore.PathsChangedSince`), moves the files back, all or none
  (`internal/audiobooks/restore_files.go`), and only then stages the DB. (TASK-04, redone
  before TASK-06)
- **A restore drops every write after the point**, including other jobs and user edits.
  The restore preview lists the other runs that wrote since the point and needs typed
  confirmation; the old live DB is kept as the restore's `previous/` (existing
  undo-restore). (TASK-02, TASK-04)
- **Two overlapping runs:** restoring the older point undoes both; the preview says so. (TASK-04)
- **Pinned files grow disk:** caps and the free-space guard. (TASK-01)
- **Lock contention:** taking a point must not take the archive's backup resource lock,
  so the daily archive never makes a write run fail. (TASK-01)
- **Restore across a release:** refused by the same compat check archive restores use. (TASK-02)

## Tasks

| Task | Model | Depends on | Can run beside |
| --- | --- | --- | --- |
| [TASK-01](TASK-01-core-restore-points.md) Core: take, release, list, retention, guard | Opus | none | TASK-05 |
| [TASK-02](TASK-02-stage-restore-from-point.md) Core: stage a restore from a point | Opus | TASK-01 | TASK-03 |
| [TASK-03](TASK-03-write-runs-take-points.md) Books: each write run takes one point | Opus | TASK-01 | TASK-02 |
| [TASK-04](TASK-04-failure-restore-offer.md) Failure threshold, restore offer, file revert first | Opus | TASK-02, TASK-03 | TASK-05 |
| [TASK-05](TASK-05-web-restore-action.md) Web: "Restore to before this run" action | Sonnet | TASK-04's route shape (can stub first) | TASK-01 |
| [TASK-06](TASK-06-rehearsal.md) Rehearsal on a prod clone | Claude | all | none |

## Shared start block

```bash
REPO=/path/to/audiobook-organizer
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/<topic>" -b agent/<topic> origin/main
cd "$REPO/.worktrees/<topic>"
```

Line numbers drift: find each named function with `grep -n` first. Anything under
`core/` also needs `make -C core ci-gates` (and `make -C core coredoc` if it trips).
