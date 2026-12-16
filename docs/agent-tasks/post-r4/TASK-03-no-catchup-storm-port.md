<!-- file: docs/agent-tasks/post-r4/TASK-03-no-catchup-storm-port.md -->
<!-- guid: 09364492-f866-4b93-a9f8-a5df538d1533 -->

# TASK-03: Port the first-boot "no catch-up storm" check onto the frozen R2 store (R3-NO-CATCHUP-PORT)

**Gate:** EXECUTE AUTONOMOUSLY. Test-only change. Worktree, PR, admin-merge (HANDOFF §4).
**Priority:** P2 · **Effort:** S-M · **Recommended:** Go implementer comfortable with fake clocks · **Depends on:** none

## ⛔ START HERE

```bash
git fetch origin
git worktree add ../audiobook-organizer-nocatchup -b agent/no-catchup-port origin/main
cd ../audiobook-organizer-nocatchup
```

## Why

`TestCutover_NoCatchUpStorm` checked that the first boot on core's scheduler does
not fire a backlog of overdue jobs. It booted a store that HEAD had run over with
the M4 cutover step. When R3-02b2 deleted M4 (the upgrade floor), the test went
with it. The guarantee it pinned still matters: a restart must never set off every
scheduled job at once. The `TODO.md` inbox entry **R3-NO-CATCHUP-PORT** tracks it.

## Facts

- The frozen R2 fixture `internal/books/r2store_fixture_test.go` already carries the
  scheduler clocks the old scenario imported (see its comment near line 380):
  window run 23:30 Tuesday 2030-03-05, `db_optimize` on, last weekly sweep 160 h
  before, metadata-refresh with no clock.
- The old test's assertions, as the spec phrases them (`docs/specs/platform-core/`,
  05-tasks §5T.9): only the on-start kinds fire; no kind fires before HEAD's next
  due instant (LastDue + every); every imported clock fires next at that instant,
  except an on-start kind, whose next scheduled run is one interval after the boot;
  an unclocked kind is seeded at the first poll.
- Find the deleted source for reference: `git log --all -S'func TestCutover_NoCatchUpStorm' --oneline`.
  If history doesn't have it, work from the spec text above.
- The schedparity build tag: `make test-schedparity` runs
  `go test -tags schedparity -run '^TestScheduleParity_AllDefinitions$' ./internal/books`.
  `internal/arch/schedparity_runs_test.go` lists the tests that must run under the tag.

## What to do

1. Write `TestCutover_NoCatchUpStorm` (keep the name; the spec rows cite it) in
   `internal/books` under `//go:build schedparity`. Boot over the R2 fixture with the
   fake clock and assert the rules above.
2. Add it to `make test-schedparity`'s `-run` regex and to
   `internal/arch/schedparity_runs_test.go`'s list.
3. Run `make test-schedparity` and `go test ./internal/arch/...`.
4. Check off **R3-NO-CATCHUP-PORT** in `TODO.md` (a direct edit is allowed for check-offs).
5. Add a headerless `changelog.d/` fragment.

## Don't

- Don't loosen an assertion to get green. If the scheduler really does storm,
  stop and write up what you saw in the PR. That would be a production bug.
