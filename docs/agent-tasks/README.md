<!-- file: docs/agent-tasks/README.md -->
<!-- guid: 7a1e0c44-9d2b-4f08-bc31-2e5a6b7c8d90 -->

# Agent Task Package

> **Outside AI on a fresh clone: start at [`HANDOFF.md`](HANDOFF.md).** It has setup, the
> rules, and every outstanding task in priority order (refreshed 2026-12-16, after R4).

This folder is a **self-contained, manually-run work queue**. Each `TASK-*.md`
file is a complete, copy-pasteable brief that a single AI agent — even a weak one
(Haiku, an older GPT) — can execute end to end without any other context.

You (the human) drive it: pick a task, paste it into an AI agent, let it work,
review, merge. The `ORCHESTRATION.md` + `run-sweep.sh` show how to run several
tasks in parallel on isolated git worktrees.

> This is **not** the automated burndown bot (TODO.md → GitHub issues). These are
> in-repo markdown briefs for hands-on runs.

## Current burndown — [`todo-completion-2026-09/`](todo-completion-2026-09/) (2026-09-10)

**Start here.** [`BREAKDOWN-2026-09-10.md`](todo-completion-2026-09/BREAKDOWN-2026-09-10.md)
is the live burndown: 187 briefs (111 carried forward from the 2026-08-21 package with
their ids, 35 from a read-only codebase audit, 41 for data-loss/security `TODO.md`
items that had no brief — 13 of those are held for an owner decision, not worker tasks).
Read [`FINAL-ANALYSIS-2026-09-10.md`](todo-completion-2026-09/FINAL-ANALYSIS-2026-09-10.md)
first: it is the adversarial pass over the package, the recommended cut line
(matrix §A rows 1–64) and the wave plan. Pick a cut line in
[`PRIORITY-MATRIX.md`](todo-completion-2026-09/PRIORITY-MATRIX.md) (risk-ordered ×
effort-ordered); every DONE/STALE/REAL verdict with its evidence is in
[`RECONCILIATION-2026-09-10.md`](todo-completion-2026-09/RECONCILIATION-2026-09-10.md).
The 2026-08-21 package it replaces is archived at
[`../archive/agent-tasks/todo-completion-2026-08-21/`](../archive/agent-tasks/todo-completion-2026-08-21/).
The package is generated from `state/merged.json` by `state/tools/` — regenerate, never
hand-edit its tables.

## Live workstreams (verified against HEAD, 2026-08-11)

**These ten folders are what actually lives in this directory.** Every row was verified by
locating the concrete code artifact each brief promised and grepping for it at HEAD — a ✅ in
a brief is not evidence. Full per-brief evidence with `file:line` citations is in
[`docs/audits/2026-08-11-docs-inventory.md`](../audits/2026-08-11-docs-inventory.md).

**Nothing here is archive-ready.** All ten are ACTIVE or PARTIAL.

| Folder | State | Briefs done | Blocked on |
|---|---|---|---|
| [`abs-sync/`](abs-sync/) | ACTIVE | **10 / 10 written** (index lists 12; TASK-11 and TASK-12 have no brief) | 9 live TODO items; TASK-12's three identity gaps are absent at HEAD |
| [`bug-techdebt/`](bug-techdebt/) | ACTIVE | 5 / 7 | TASK-01 warn-log absent; TASK-02 `staticcheck` exits 1 (5 test-file findings, post-completion drift); TODO #33/#34 |
| [`dedup-pipeline-hardening/`](dedup-pipeline-hardening/) | **PARTIAL — closest to archivable** | 5 / 5 code + 1 operational | ~~contradictory bookkeeping~~ **resolved 2026-08-12**: the prod drain *did* run (prod journal, `apply=true dismissed=7891`); `TODO.md` was stale and is corrected. Now blocked only on T03 (the **sandbox** purge wave, still unrun) and T13 |
| [`error-correction-2026-07/`](error-correction-2026-07/) | ACTIVE | 10 / 13 (inline in `TASKS.md`, no `TASK-*.md` files) | T03 sandbox purge, T04 prod deploy, T13 docs truth-up — the only genuine unchecked boxes in the whole directory |
| [`ux-small-items/`](ux-small-items/) | ACTIVE | 4 present + 1 partial + 1 N/A-by-design / 8 | TASK-05 and TASK-08 have zero implementation; TODO #5/#28/#29 |
| [`torrent-relocation/`](torrent-relocation/) | ACTIVE — **human-gated** | 1 / 7 | TASK-02's STOP-FOR-HUMAN Deluge spike never opened, blocking T03–T07 |
| [`ai-responses-migration/`](ai-responses-migration/) | ACTIVE — **on hold** | 0 / 5 | explicit do-not-start-without-greenlight hold, never lifted |
| [`responses-api-migration/`](responses-api-migration/) | ACTIVE — **on hold** | n/a (`HOLD-STATUS.md` only) | hold never lifted; the doc trails the 2026-07-16 C/D closures |
| [`community-fingerprint-index/`](community-fingerprint-index/) | ACTIVE — **awaiting approval** | n/a (`AWAIT-APPROVAL.md` only) | design spec still `Draft — STOP-FOR-HUMAN`; TODO #13 |
| [`workflow-system/`](workflow-system/) | ACTIVE — **stale gate** | n/a (`AWAIT-APPROVAL.md` only) | superseded 2026-07-18 by an owner-approved plan (`docs/plans/2026-07-13-workflow-system-implementation-plan.md`) that this gate file was never updated to point at |

> ⚠️ **`run-sweep.sh` cannot drive four of these ten.** It discovers work with
> `find -maxdepth 1 -name 'TASK-*.md'`, but `community-fingerprint-index`, `workflow-system`,
> `responses-api-migration` and `error-correction-2026-07` contain no `TASK-*.md` files —
> they use `AWAIT-APPROVAL.md`, `HOLD-STATUS.md`, and `TASKS.md` respectively.
>
> **It now says so.** As of v1.4.0 the script exits **2** with a diagnostic naming what the
> package contains instead and what the gate means, rather than creating no worktrees and
> printing "Next steps" as though it had worked. (Exit **1** remains "no such workstream", so
> a typo and an unparseable package are distinguishable.) `set -e` could never have caught the
> old behaviour: iterating an empty list is not a command failure.

## Completed workstreams (archived)

Planning + cost/efficiency rationale for the 2026-07-01 set is in
[`BREAKDOWN-2026-07-01.md`](../archive/2026-07-consolidation/agent-tasks/BREAKDOWN-2026-07-01.md) (three buckets: authored as
briefs / needs-brainstorm / operational-no-task, plus per-task model tier and the
same-file collision→wave table).

| Folder | What | Priority | Tasks |
|--------|------|----------|-------|
| [`consultancy-roadmap/`](../archive/2026-07-consolidation/agent-tasks/consultancy-roadmap/) | **2026-07-02 consultancy evaluation** implementation tasks — Tier-0 live-defect fixes (CONSULT-1..8), backend-mode toggle, dedup drain/recalibration/auto-resolve, shutdown correctness, ops hardening ([roadmap](../consultancy/00-ROADMAP.md)) | **P0–P3** | 31 |
| [`dedup-hardening/`](../archive/2026-07-consolidation/agent-tasks/dedup-hardening/) | Close the residual exact-layer false-positive leak + defensive guards (DEDUP-INTRO-1 residual, CONS-15, CONS-FRAG-2) | **P1** | 3 |
| [`ci-flaky-fixes/`](../archive/2026-07-consolidation/agent-tasks/ci-flaky-fixes/) | Make the mock-freshness + 2 flaky-test gates trustworthy | **P1** | 3 |
| [`library-ui/`](../archive/2026-07-consolidation/agent-tasks/library-ui/) | Saved filter presets, tag search, Ollama link, Library stale-cache bugfix | P2 | 4 |
| [`dedup-dataset/`](../archive/2026-07-consolidation/agent-tasks/dedup-dataset/) | Labeled-dataset follow-ups: relation classifiers, live-capture, JSONL export (C5, C5-sig, C5-folder, C7, C8) | P2 | 5 |
| [`provenance-hash-chain/`](../archive/2026-07-consolidation/agent-tasks/provenance-hash-chain/) | Download-hash field + integrity alert (HASH-CHAIN-1/3) | P2 | 2 |
| [`perf-cleanup/`](../archive/2026-07-consolidation/agent-tasks/perf-cleanup/) | RunItems migration, caching fast-paths, config-shim retire (ARCH-4b, MAYDEPLOY-H5/H7, NUTSDB, CONS-13) | P3 | 5 |
| [`logging-slog/`](../archive/2026-07-consolidation/agent-tasks/logging-slog/) | Wire `logging.Info(ctx)` into the remaining raw-slog op paths (SLOG-W13 residual) | P3 | 3 |

Each workstream folder has its own `README.md` (overview + wave table),
numbered `TASK-NN-*.md` briefs, an `orchestration.md`, and a `run.sh`.

> **Archived (shipped) workstreams** live in
> [`../archive/agent-tasks/`](../archive/agent-tasks/): `transcription-matching/`,
> `dedup-intro-falsepositive/`, `dedup-ui/`, `system-docs/` — all verified
> complete on 2026-07-01 (see BREAKDOWN doc).

## How to run ONE task (the simple path)

1. Open the `TASK-*.md` file.
2. Paste its **entire contents** into a fresh AI agent session, prefixed with:
   *"You are an autonomous coding agent. Execute this task exactly. Do not skip
   the START HERE setup. Stop and report if any acceptance criterion fails."*
3. When the agent reports done, review its PR and merge it.

## How to run MANY tasks in parallel

See [`ORCHESTRATION.md`](ORCHESTRATION.md) and run [`run-sweep.sh`](run-sweep.sh).
It creates one git worktree per task and emits a ready-to-paste prompt file for
each, so you can fan several agents out at once without them colliding.

## Claude drives Codex CLI (no hand-off)

Piloted 2026-12-19 on [TASK-09](finish-2026-12/TASK-09-author-asin-backfill.md)
(codex-cli 0.179.0, signed in with ChatGPT). Claude starts Codex non-interactively,
watches its JSON event stream, reviews the diff, sends fixes back on the same Codex
thread, then opens and merges the PR. Nobody pastes a task file anywhere.

### Commands

The scripts live in [`codex/`](codex/). Run logs go to `~/ai/codex-runs/<topic>-<stamp>/`
(`prompt.md`, `events.jsonl`, `last-message.md`, `usage-before.txt`, `usage-after.txt`).

```bash
C=/path/to/audiobook-organizer/docs/agent-tasks/codex

# 1. Plan budget first: the 5-hour and weekly windows of the ChatGPT plan.
$C/usage.sh

# 2. Fresh worktree off origin/main + preamble + task file, Codex in the background.
#    effort: low (Haiku-sized), medium (Sonnet), high (Opus). Optional 4th arg: extra notes.
RUN=$($C/launch.sh <topic> docs/agent-tasks/<folder>/TASK-xx.md medium)

# 3. Block (in a background shell) until it exits; records usage before/after.
$C/wait.sh "$RUN"

# 4. Peek while it runs: one line per command / message / file change.
python3 $C/summarize.py "$RUN/events.jsonl" 15

# 5. Follow-up on the same Codex thread (keeps its context).
TID=$(head -1 "$RUN/events.jsonl" | python3 -c 'import json,sys;print(json.load(sys.stdin)["thread_id"])')
codex exec resume "$TID" --json -o "$RUN/last-message-2.md" - < followup.md > "$RUN/events-2.jsonl"
```

`launch.sh` runs `codex exec -s workspace-write -c approval_policy=never` with a
private `GOCACHE` under the run dir (the only `--add-dir`), the shared module cache
read-only, `GOPROXY=off`, the prompt on stdin, `--json` to `events.jsonl`. Codex leaves its changes uncommitted. Claude then reads the whole diff,
fixes or resumes, runs build, `go vet ./...` and the task's tests outside the sandbox,
commits, rebases on main, opens the PR and merges it.

### Pitfalls

- **stdin.** `codex exec "prompt"` with stdin left open prints "Reading additional input
  from stdin" and waits. Pass the prompt as `-` with `< file`, or redirect `</dev/null`.
- **Git is read-only inside the sandbox.** Codex can't write `index.lock` / `HEAD.lock`
  even with the git dir in `--add-dir`, so it can't commit. The preamble tells it not to;
  Claude commits.
- **No escalation.** `approval_policy=never`: nothing leaves the sandbox. Loopback tests
  (local listeners) fail there; Codex names them and Claude runs them. The owner's
  `~/.codex/config.toml` now has `approvals_reviewer = "user"` (it was `auto_review`,
  which let an AI reviewer approve sandbox escapes without asking anyone).
- **Never let Codex write a shared Go cache.** A sandboxed agent that can write the
  shared `GOCACHE` or `GOMODCACHE` can poison later builds outside the sandbox. Each run
  gets its own `GOCACHE` (the first build in a run is a cold one, a few minutes) and
  reads the module cache without write access. Delete `$RUN/gocache` when done.
- **`go vet ./...`, not just the task's packages.** A new exported `*PebbleStore` method
  breaks `internal/plugins/maintenance/pebble_api_gen_test.go` (regenerate with the
  `go:generate` line in `pebble_api_test.go`) and every test fake embedding it. Codex
  missed this once.
- **Parallel runs touch the same generated files** (`store.go`, mocks,
  `pebble_api_gen_test.go`, `keyfamilies.go`). Merge one, rebase the next, regenerate
  `pebble_api_gen_test.go` instead of hand-merging it.
- **`internal/books` tests take ~10 minutes** and hit the default 10m timeout under
  load. Use `-timeout 25m`.
- **`make ci` needs web deps** (`make web-deps`, network). Codex skips it.
- **Duplicate runs.** The ChatGPT Codex app may already be on the same HANDOFF row in
  `~/.codex/worktrees/<row>/`. Check `git worktree list` before starting.
- **An old local branch** with the task's topic name (from a merged PR before the history
  rewrite) makes `worktree add -b` fail. Pick another topic name.
- **`exec resume` takes no `-s`/`--add-dir`.** It reuses the thread's settings.

### Cost (2026-12-19)

| Task (size) | Wall time | Commands | Input tokens (cached) | Output | 5-hour window |
| --- | --- | --- | --- | --- | --- |
| TASK-09 author ASIN backfill (Sonnet) | 28 min | 59 | 6.4M (6.3M) | 13.4k | 23% |
| TASK-01b iTunes clone rest (Opus, effort high) | 16 min | 71 | 9.9M (9.7M) | 22.2k | ~34% |
| TASK-08g upgrade cursor key (Haiku, effort low) | 7 min | 20 | 1.2M (1.2M) | 5.4k | ~22% with 08c (side by side) |
| TASK-08c review decisions family (Sonnet) | 11 min | 53 | 4.8M (4.8M) | 11.9k | (see 08g) |
| TASK-08f summaries as Result (Sonnet) | 11 min | 46 | 4.2M (4.2M) | 10.2k | ~16% |
| prod-log TASK-04 stale rescan folders (Sonnet, Go + web) | 18 min | 52 | 4.2M (4.1M) | 10.4k | ~15% |

The binding limit is the plan's 5-hour window: two or three Sonnet-sized tasks, or one
Opus-sized, per window. A Sonnet task costs about 2% of the weekly window, an Opus one
about 5%. Check `usage.sh` before each launch and stop starting runs near 90%.

### What review caught

Codex's first commit built, vetted and passed its tests. Review still found two real
gaps, both fixed through `resume`:

- `NotWhile` was missing `books.ai.author-scan-apply`, which also merges authors.
- Live mode checkpointed every 250 ASINs, so a crash could drop writes from the
  `written` audit on resume. It now checkpoints after every write.

Later runs: Codex missed the generated `pebbleAPI` test interface (TASK-08g), and its
review-decision overlay failed a whole run on one undecodable row (TASK-08c). Both were
fixed by Claude before merge.

Treat Codex output like any outside contributor's PR: read the whole diff, check each
"must not" in the task, and re-run the tests yourself.

## Generic subagent roster (portable — no project-specific agent names)

Every task names a **recommended subagent by capability**, so it works with any
AI tool. Map these to whatever your tool calls them:

| Role | Use for | Typical model tier |
|------|---------|--------------------|
| **code-exploration subagent** | read-only: find files, trace call paths, map a subsystem before editing | cheap/fast |
| **go-backend subagent** | implement Go changes in `internal/**` | mid |
| **frontend subagent** | implement React/TypeScript in `web/src/**` | mid |
| **test-writing subagent** | author Go `_test.go` / Vitest / Playwright tests | mid |
| **code-auditing subagent** | review a diff for bugs, security, convention violations | strong |
| **documentation subagent** | write/restructure markdown docs + Mermaid diagrams | mid |
| **conflict-resolution subagent** | resolve git rebase conflicts, preserving both intents | strong |

A task may suggest splitting itself: e.g. *"first a code-exploration subagent to
confirm the insertion point, then a go-backend subagent to implement, then a
test-writing subagent."* Follow that split when the task is large.

## Universal protocol — EVERY task obeys these

Each task repeats the critical bits inline (weak models don't follow links), but
here is the canonical version.

### 1. Worktree + fresh base (NON-NEGOTIABLE)

Never edit on `main`. Never edit in the primary checkout. Always:

```bash
REPO=/path/to/audiobook-organizer   # adjust to your clone
SLUG=<task-slug>                                                 # from the task file
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/$SLUG" -b "<branch-from-task>" origin/main
cd "$REPO/.worktrees/$SLUG"
git rebase origin/main      # ensure a fresh base before any edits
```

When finished, clean up: `git -C "$REPO" worktree remove "$REPO/.worktrees/$SLUG"`.

### 2. File headers (MANDATORY)

Every file you **create** gets a two-line header: `file:` and a fresh `guid`.
There is no `version` or `last-edited` line in any header (CLAUDE.md, "File
Headers — `file` and `guid` Only"); git history is the version record. Older
briefs that say "bump the header" or show a `version:` line are superseded by
this rule.

- **Go files** (first lines, before `package`):
  ```go
  // file: internal/pkg/name.go
  // guid: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx
  ```
- **All other files** (md/yaml/json/ts/tsx/sh) use HTML/line comments with the
  same two fields. Keep an existing file's `guid`; only generate a new one for a
  brand-new file.

### 3. Commit + PR + merge

- Conventional commit: `type(scope): summary` (feat/fix/refactor/test/docs/chore/perf/ci).
- End every commit body with:
  ```
  Co-Authored-By: Claude Opus 4.8 <noreply@anthropic.com>
  ```
- `gh pr create` then `gh pr merge <n> --rebase` (this repo uses rebase/FF, never squash).

### 4. Build + test gate (before opening a PR)

```bash
go build ./...
go test ./<changed-packages>/ -count=1     # exact packages named in the task
# frontend tasks also: cd web && npm run build && npm test
```

> **Known CI noise (not your fault, do not chase):** the **Mock Freshness** check
> fails on every branch due to a `mockery` version drift (`interface{}`→`any`);
> and `TestBackupEndpointsErrors` / `TestScanService_MultiChapterAudiobook` are
> pre-existing flaky tests. Your gate is your changed packages passing locally.
> See [`dedup-intro-falsepositive/`](../archive/agent-tasks/dedup-intro-falsepositive/) sibling note and
> the `flaky-tests` follow-up in this repo's TODO.md.

## Definition of Done (every task)

- [ ] Worked in a worktree branched off fresh `origin/main`.
- [ ] All acceptance criteria in the task file are checked.
- [ ] Changed-package tests pass locally; new behavior has a test.
- [ ] New files have `file`/`guid` headers; no `version`/`last-edited` line added anywhere.
- [ ] Conventional commit with the Co-Authored-By trailer.
- [ ] PR opened and rebase-merged.
- [ ] Worktree removed.

## Coding standards

Org standards live in the `.standards/` submodule and `.github/instructions/`.
Key Go/TS rules and the file-header spec are referenced from each task. When in
doubt, match the surrounding code's style.
