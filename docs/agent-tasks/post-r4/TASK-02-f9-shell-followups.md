<!-- file: docs/agent-tasks/post-r4/TASK-02-f9-shell-followups.md -->
<!-- guid: 922c778a-f274-4848-8a94-967208609cd0 -->

# TASK-02: Web shell (F9-03) follow-ups: missing spec tests and leftovers

**Gate:** EXECUTE AUTONOMOUSLY. Do item 1 first; items 2-4 are verify-then-fix. Worktree, PR, admin-merge (HANDOFF §4). Do not deploy.
**Priority:** P2 · **Effort:** M · **Recommended:** Go + TypeScript implementer · **Depends on:** none

## ⛔ START HERE

```bash
git fetch origin
git worktree add ../audiobook-organizer-f9-followups -b agent/f9-followups origin/main
cd ../audiobook-organizer-f9-followups
make web-deps
```

Read `CLAUDE.md`, then `docs/specs/platform-core/` for the shell (search it for
`F9`, `createShell`, `D13`).

## Background

R4 (v0.235.0, live on prod since 2026-12-16) shipped the F9-03 flip: the web UI
boots on core's shell (`createShell`, `core/web/packages/shell`), books' pages
live under `/books/...`, and old addresses 302 to their new homes
(`internal/books/ui_redirects.go`). The flip PR was #5362; follow-ups were
#5365 and #5387, plus the E2E port in `10261454`. These items were left open.

## Items

1. **Spec tests named by the F9-03 brief were never written.**
   `docs/agent-tasks/platform-core/F9-03-f9-flip-shell-adoption.md` names
   `TestABOManifestBootsWithShell`, `TestUIAppIDMismatch` and
   `TestBasicGate_SPAOptionsExemptAssets`. `grep` finds none of them at main
   `69c9317c`. Read the brief's description of each test, check that the behavior
   it pins exists, and write it. If a behavior turns out to be missing, that is
   a bug: fix it in the same PR and say so in the description.
   Known constraint: the kernel mounts `ui.Handler` only when `app.Options.UI` is
   non-zero, and `ServesSPA` plus `UI` together is a boot error (pinned on purpose).
   Gin asset-suffix routes are Basic-gated on purpose (`TestBasicGate_HEADExemptRules`).
   Don't "fix" those.
2. **ABO's own SSE stream beside the shell's realtime.** After the flip the page
   may open two event streams: books' legacy SSE and the shell's realtime
   (`core/web/packages/shell/src/realtime/`). Check in the browser devtools
   (`make run`, log in, Network tab, filter `eventsource`). If two streams are
   open, move books' consumers onto the shell's realtime client and delete
   the legacy stream client. Keep the server endpoint unless nothing else uses it.
   If only one stream is open, write that in the PR and skip this item.
3. **`web/src/theme.ts` test-only?** At the flip it was imported only by tests.
   Check the current imports (`grep -rn "theme'" web/src`). If production code no
   longer imports it, delete it and point the tests at the shell's theme.
4. **Connection status chip.** The flip notes list "connection chip" as open.
   Check whether the shell top bar (`core/web/packages/shell/src/layout/TopBarFrame.tsx`)
   shows connection state from the realtime client. If it does, skip this item. If not,
   add it to the shell. It goes in core, so keep it app-neutral, and run
   `make -C core coredoc` if a registration changes.

## Verify

- `go test ./internal/books/... ./internal/server/... ./core/...` (core: run
  `make -C core ci-gates` if you touched `core/`), `make web-test`, and the E2E
  specs you touched (`make test-e2e`, or `npx playwright test <spec>` in `web/`).
- A headerless `changelog.d/` fragment.

## Don't

- Don't change page addresses or redirects. The owner chose 302s over spec D13.
- `core/` is being split into its own repo (mediacore). Don't add any import from
  `core/` to books code.
