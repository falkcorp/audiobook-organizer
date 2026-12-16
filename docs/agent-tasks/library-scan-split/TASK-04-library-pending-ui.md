<!-- file: docs/agent-tasks/library-scan-split/TASK-04-library-pending-ui.md -->
<!-- guid: eefe17b8-f772-4a30-b3be-553b1e6a5227 -->

# TASK-04 — Show pending folders in the Library

**Priority:** P2 · **Effort:** M · **Depends on:** TASK-01

## ⛔ START HERE

```bash
REPO=~/repos/github.com/jdfalk/audiobook-organizer   # adjust to your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/scan-split-pending-ui" -b agent/scan-split-pending-ui origin/main
cd "$REPO/.worktrees/scan-split-pending-ui"
```

Read [README.md](README.md) in this folder first: it lists the design holes
this task must not reopen.

## Goal

Files the fast scan found are discoverable in the Library before the deep job
reaches them, with only what the path tells us.

## Design

- API: `GET /api/v1/library/pending?state=&after=&limit=` (perm
  `PermLibraryView`), registered in `internal/server/wire_library_routes.go`.
  Each item: id, folder, title guess (folder name, cleaned the way
  `extractInfoFromPath` cleans it, without reading tags), author guess (parent
  folder name when the root layout is Author/Title), file count, size,
  first seen, state, last error, attempts. Plus totals
  (`CountScanPending`). `POST /api/v1/library/pending/:id/retry` (perm
  `PermScanTrigger`) resets a `failed` row to `pending` and enqueues the
  deep job with that id.
- Web: `web/src/pages/Library.tsx` gets a "Pending scan (N)" chip next to the
  existing filter chips; clicking shows a list (own component file, e.g.
  `web/src/components/library/PendingScanList.tsx`) with a "Waiting for deep
  scan" / "Processing" / "Failed: <error>" badge and a Retry button on failed
  rows. No edit, organize, merge or delete actions on pending rows. Refresh on
  the core events the deep job emits, or poll every 15s while the list is open.
- Add the API client in the web api module the Library page already uses.
- Pending rows never appear in book counts, search, ABS, dedup (README hole 9);
  this task only reads them.

## Tests

Handler test (paging, totals, retry state change); Vitest for the chip count,
the list badges and the retry button; no Playwright needed.

## Done when

`make test-all` targeted runs pass, changelog fragment, PR admin-merged.
