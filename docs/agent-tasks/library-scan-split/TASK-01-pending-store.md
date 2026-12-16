<!-- file: docs/agent-tasks/library-scan-split/TASK-01-pending-store.md -->
<!-- guid: 16bdef16-39ab-40be-964a-aefd312b2cd7 -->

# TASK-01 — `scan_pending:` keyspace and store API

**Priority:** P1 · **Effort:** S–M · **Depends on:** none

## ⛔ START HERE

```bash
REPO=~/repos/github.com/jdfalk/audiobook-organizer   # adjust to your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/scan-split-pending-store" -b agent/scan-split-pending-store origin/main
cd "$REPO/.worktrees/scan-split-pending-store"
```

Read [README.md](README.md) in this folder first: it lists the design holes
this task must not reopen.

## Goal

A durable holding space for folders the fast scan found new or changed, which
the deep job drains and the Library lists. Nothing reads it except those.

## Design

- Key: `scan_pending:<sha256(folder path) hex>`; value JSON:
  ```go
  type ScanPending struct {
      ID         string    // the hash in the key
      Folder     string    // absolute folder path (the unit of work)
      Root       string    // import root or library root it is under
      Files      []ScanPendingFile // path, size, mtime (unix), reason: "new"|"changed"|"dirty"
      FileCount  int
      TotalBytes int64
      FirstSeen  time.Time
      LastSeen   time.Time // updated by every fast scan that still sees it
      State      string    // "pending" | "processing" | "failed"
      RunID      string    // the deep run holding it while State == "processing"
      Attempts   int
      LastError  string
  }
  ```
- Store methods (on the books store interface the scanner uses, PebbleStore,
  and MockStore via `make mocks`; check whether the MemStore/memdb twin needs
  one, as other families do):
  `UpsertScanPending(ctx, ScanPending) error` (never overwrites a row in
  `processing`, returns a sentinel `ErrScanPendingBusy` instead),
  `GetScanPending(ctx, id)`, `ListScanPending(ctx, state string, after string, limit int)`
  (paged by key), `CountScanPending(ctx) (rows, files int, err)`,
  `ClaimScanPending(ctx, ids []string, runID string) (claimed []ScanPending, err)`
  (pending/failed -> processing, atomic per row under the store's lock),
  `ReleaseScanPending(ctx, id, err error)` (failed + LastError, Attempts++),
  `DeleteScanPending(ctx, id)`, `ReclaimStaleScanPending(ctx, alive func(runID) bool)`.
- Register the family in `internal/books/store/keyfamilies.go`.
- Add `ResScanPending Resource = "scan_pending"` to `pkg/ops/effects.go`
  (constant + `Resources()`), with a comment like `ResLibraryScan`'s.
- Writer-gate rows for the new methods wherever the maintenance writer table
  (`internal/maintenance/resources/resources.go`) needs them (follow how
  `split_book_candidate:` methods are listed, if they are).

## Tests

Round trip; upsert does not clobber `processing`; claim is exclusive under
concurrent callers (`-race`, two goroutines claim the same ids, each id claimed
once); paging; count; reclaim only touches rows whose run is not alive.

## Done when

`go test -race ./internal/books/store/... ./pkg/ops/...` pass, mocks regenerated,
changelog fragment added, PR admin-merged.
