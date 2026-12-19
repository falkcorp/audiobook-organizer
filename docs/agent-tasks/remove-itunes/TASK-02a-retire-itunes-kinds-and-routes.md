<!-- file: docs/agent-tasks/remove-itunes/TASK-02a-retire-itunes-kinds-and-routes.md -->
<!-- guid: ece9cc80-c396-418f-8065-60edf01c6fe6 -->

# TASK-02a: remove the iTunes features in Go

**Model:** Opus · **Priority:** P2 · **Effort:** L · **Topic:** `remove-itunes-features`

Read the README's rules first. Nothing in this task changes data or files on disk.

## Remove

- `internal/itunes/` and `internal/itunes/service/` (importer, ITL/XML read and write,
  fingerprints, PID repair, playlist sync, transfer, regroup, preview), except anything
  TASK-04 still needs to read existing rows (decide per symbol, say which in the PR).
- `internal/plugins/itunes/` (`books.itunes.position-sync`).
- Maintenance ops/jobs: `itunes.import`, `itunes.heal`, `itunes.regroup`,
  `itunes.playlist-import`, `itunes.path-reconcile`, `itunes.path-repair`,
  `itunes.backfill`, `itunes.sync` and their files
  (`internal/plugins/maintenance/itunes_{regroup,playlist_import,stale_path_fixer,protected_roots}.go`
  where only these use them, `internal/maintenance/jobs/{backfill_itunes_positions,recompute_itunes_paths}.go`,
  `internal/reconcile/itunes_heal.go`, `internal/merge/itunes_transfer.go`).
- Routes: every `/api/v1/itunes/*` route, `/api/v1/operations/itunes-path-*`, the
  handlers in `internal/server/handlers/itunes.go`, `internal/server/itunes_ops.go`,
  `internal/server/itl_paths.go`. Update the hand-kept route lists (`credential_routes_test.go`
  and friends; see HANDOFF section 4).
- `internal/server/itunes_writeback_cleanup.go` stays (it purges the old write-back keys).

## Keep (do not touch)

`itunes.clone-into-library`, `relink-missing-to-itunes`, every guard, the BookFile and
Book iTunes fields, `book_file_pid:`, `pathutil.UnderFrozenITunesTree`.

## How

- Retire each removed kind with `kindrename` (`books.retired.<id>`) so saved runs and
  schedules still load; add the def IDs to the retired list the way earlier removals did
  (grep `RetiredKind`).
- Config keys stay for now (TASK-02c); code that read them goes.
- Run `make ci`, the deadcode ratchet, `internal/arch` tests and `make mocks-check`.
