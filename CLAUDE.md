<!-- file: CLAUDE.md -->
<!-- guid: 3c4d5e6f-7a8b-9c0d-1e2f-3a4b5c6d7e8f -->

# CLAUDE.md

This is an **audiobook organizer** — Go backend + React/TypeScript frontend.

## Coding Standards

Org-wide coding standards are in the `.standards/` git submodule (cloned from `https://github.com/falkcorp/.github`).
Always clone with `git clone --recurse-submodules` so these are available.

Key files:
- **File headers (MANDATORY):** `.standards/instructions/file-headers.md` — **except the
  version rule: headers here carry `file` and `guid` only, no `version` or `last-edited`.**
  See "File Headers — `file` and `guid` Only" below; it overrides the standard.
- **Go rules:** `.standards/instructions/go.md`
- **TypeScript rules:** `.standards/instructions/typescript.md`
- **Commit format:** `.standards/instructions/commit-messages.md`

## File Headers — `file` and `guid` Only (MANDATORY)

Owner rule, 2026-12-12. Replaces the 2026-12-07 "bump only at release" rule and overrides
`.standards/instructions/file-headers.md`, which still asks for `version` and `last-edited`.

- **Every header has two fields:** `file:` (the repo-relative path) and `guid:` (a stable
  id). Nothing else: no `version:` line and no `last-edited:` line, in any file, ever.
- **New file:** add `file` and a fresh lowercase guid (`uuidgen | tr A-Z a-z`).
- **Existing file:** keep its guid. A rename or move updates `file:` and keeps the guid.
- **Generators** (`DO NOT EDIT` files, goldens, JSON `_header` objects) emit the same two
  fields. Never put a version, date or timestamp in a generated header.
- **History is git.** `main` is linear (merge queue, rebase only), so `git log --follow`
  is the version record of any file.

**Why:** a version line in the header was a merge conflict between any two PRs touching
the same file, and the release-time bump that replaced it still meant a 1,500-file PR per
release that the CI bot could not even push. The ids are worth keeping; the version
numbers were not.

## Concurrency — Prefer Multi-Core Design (MANDATORY)

Any loop that iterates a whole-library-scale collection (books, book files, dedup
candidates, authors — hundreds/thousands+ items) and does meaningful per-item work
(a DB read/write, network call, hashing/fingerprinting, fuzzy-string comparison, or
subprocess call) **must** be written with concurrency in mind from the start, not
bolted on later. A `dedup.full-scan` run went silent for 3+ hours at 100% CPU on a
single core on 2026-07-05 because its "unified scoring" pass was a plain
`for range books` loop with no worker pool — see
[`docs/audits/2026-07-05-concurrency-single-threaded-hotspots.md`](docs/audits/2026-07-05-concurrency-single-threaded-hotspots.md)
for the full list of similar hotspots found across the codebase and the fix patterns
that apply to each shape of problem.

- Default to a bounded worker pool (`errgroup.Group` + `SetLimit`, or a semaphore
  channel) sized to `runtime.NumCPU()` for CPU-bound work, or a smaller fixed
  concurrency for network-bound work that respects the target's own rate limits.
  Never fan out unbounded goroutines over an unbounded collection.
- If the loop has a pairwise/O(n²) shape (comparing every item against every other
  item — e.g. signature/fingerprint similarity scans), shard the outer loop across
  workers rather than parallelizing the inner loop alone; watch for shared mutable
  state (a dedup-key map, etc.) that needs its own lock or sharding.
- If the loop's correctness depends on strict ordering or exclusive access (e.g. an
  auto-merge/auto-resolve apply path that must not double-merge a book processed by
  two workers at once), don't naively add concurrency — partition the work into
  disjoint sets (by book ID, group ID, etc.) so parallel workers can never touch the
  same row, and say so in a comment.
- When adding a new full-library maintenance/backfill op, look for an existing
  parallel sibling first (e.g. `internal/plugins/maintenance/duration_backfill.go`'s
  `registry.RunItems` call) before writing a new sequential loop from scratch —
  several serial hotspots in the audit above are sequential duplicates of an
  already-correctly-parallelized twin elsewhere in the codebase.
  **`registry.RunItems` is not parallel by default.** `RunItemsOptions.Concurrency`
  defaults to zero and `run_items.go` clamps anything below 1 up to 1, so a call
  that omits the field is an ordinary sequential loop wearing a worker-pool API.
  This section named `internal/plugins/acoustid/backfill.go` as its exemplar until
  2026-09-07 and that call omitted `Concurrency`, so the instruction was pointing
  at a nightly full-library job running on one core. Copy the field, not just the
  shape. And note what the exemplar's `Label` closure does: `run_items.go` invokes
  Label **inside each worker goroutine**, so any counter it reads needs the same
  mutex or atomic as the callback body — a plain `int` there is a data race that
  `-race` only catches if a test actually runs the op concurrently.

## Adding a Fixer — Join a Group (MANDATORY)

Owner rule, 2026-12-21. Library fixes are offered as a few grouped operations
("Fix authors and narrators", "Fix titles", "Fix series", "Fix duplicates and split
books", "Fix versions", "Fix files and paths", "Fix metadata and tags", "Check indexes
and records"), not as one long list. The table is `internal/fixgroups/fixgroups.go`.

- **Before writing a new fixer** (a Repairs-lane fixer, a maintenance job, or a
  `books.maintenance.*` kind), read the members of the group it belongs to. When one
  already covers the same rows or the same field, **extend it** instead of adding a
  second implementation.
- **A new fixer joins a group in the same PR**: add it to its group's `Members` in run
  order, with `FixOff` (and a reason) when it merges or removes books, spends AI or
  network money, rewrites audio files, or is very slow; `NeedsInput` when a group run
  cannot supply its params; `CheckOnly` when it only reports. A housekeeping job, a
  tool or a child batch goes in `NotFixers` with its reason instead.
- `TestFixGroups_EveryKindIsListed` (`internal/plugins/maintenance`) fails the build
  for a fix-family kind in no group, and `TestFixGroups_EveryListedKindIsRegistered`
  for a table entry that names no kind. Design:
  `docs/plans/2026-12-21-grouped-fix-operations.md`.

## Fix It Right (MANDATORY)

Two rules on two different axes. Do not let the first one suppress the second.

- **Scope — stay on target.** Act on what was asked. Don't batch-apply a targeted
  instruction, don't fix adjacent things nobody mentioned, don't "clean up while
  you're in there."
- **Depth — fix it properly.** Within the work you were given, when you find a real
  problem, apply the **correct** fix, not the smallest one. More refactoring and more
  changed call sites are an acceptable price. Never pre-emptively discount a fix as
  "cosmetic", "mechanical", "not worth the churn", or "we can do that later" —
  surface it with its real cost and let the user decide.

"Is this the same problem I was asked to fix?" decides whether to act.
"Is this the smallest possible change?" never does.

**The tell:** if you catch yourself explaining why the smaller change is good enough,
stop and propose the larger one instead.

**Worked example (2026-08-18).** Two callbacks threaded a database interface through
their signature — `undo.OnFileMovedFunc` at 44 methods, `versions.NotifyDelugeFunc` at
all 398 — so the implementation could reach a couple of methods. The minimal fix was to
narrow the interfaces. The correct fix was to **remove the store parameter entirely**:
the implementor already has a store and can close over it, so no interface is needed and
the coupling is deleted rather than shrunk. Related: `handlers.OrganizeStore` was
`= database.Store` (398 methods) on a comment claiming two call sites required the full
interface. Both had been narrowed refactors earlier; nothing re-checked the comment, so a
stale justification outlived its reason. **When a comment explains why something must
stay wide, verify the claim before believing it.**

## Worktree Discipline (MANDATORY)

- **NEVER** edit files directly in the main working tree
- **ALWAYS** create a worktree + feature branch before any code changes:
  `git worktree add ../<repo>-<feature> -b <branch-name>`
- **NEVER** commit directly to main — all changes go through PRs
- If you catch yourself editing main, **STOP immediately**, move changes to a worktree, and reset main

**Before any edit:** run `git worktree list` to confirm current location. If in the primary checkout (main), use EnterPlanMode (which enforces worktree creation) or manually create a worktree first.

**After creating a worktree**, make it a self-contained workspace so tooling
resolves it:

```bash
cd ../<repo>-<feature>
make web-deps         # Playwright must come from the worktree, not an orphan
                      # ~/node_modules with a different pinned version. Not a bare
                      # npm ci in web/: web/ depends on core/web's
                      # @mediacore/api-client through file:, which must be
                      # installed and built first (scripts/ci/build_web.sh deps).
```

> **Do NOT run `go work init .` in a worktree.** It was recommended here briefly
> on 2026-08-10 to quiet gopls "file not included in your workspace" noise, and it
> **breaks the build**: workspace mode changes module-graph resolution and
> re-admits the pre-split monolithic `google.golang.org/genproto` alongside the
> split `genproto/googleapis/{api,rpc}` modules, so `go build ./...` fails with
> `ambiguous import` on grpc, grpc-gateway and otel. Measured in a clean worktree:
> without `go.work` exit 0, with it exit 1. A shared parent `go.work` is not an
> option either — every worktree declares the same module path and it fails as a
> duplicate. Accept the gopls noise; verify with real `go build` / `go vet`.

**After merging:** always remove the worktree immediately after the PR merges:
```bash
git worktree remove .worktrees/<branch>   # or the full path
git worktree prune                         # cleans up any stale refs
```
Never leave merged worktrees sitting around — `git worktree list` should stay short.

**Why:** This repo has production at stake. Direct commits to main conflict with concurrent work. This is non-negotiable — no exceptions.

## Plan Before Execution

- For any refactor, migration, or multi-file change, present a **written plan FIRST** and wait for approval
- Write the plan to `PLAN.md` at the worktree root, covering: goal / files to change / ordered steps / test strategy / rollback
- Do **not** start exploring/editing files until the user confirms the plan
- Use TodoWrite to capture the plan visibly

## Status Reporting Honesty

- When reporting completion, give **EXACT counts** (e.g., `33/41 fixed, 8 remaining`) — never aggregate claims like "all done"
- If a subagent is still running, explicitly state "X subagents still in progress"
- Every status update must end with:
  - `COMPLETED: <count> — <list>`
  - `REMAINING: <count> — <list>`
  - `BLOCKED: <count> — <list>`
- **Never** use "all done", "complete", or "finished" without a number backing it up
- Never claim "all complete" until you have verified every item in the original scope

## Parallel Subagent Coordination

- Never launch overlapping waves (e.g., W9b + W9c on related files) in parallel — they will conflict on rebase
- Subagents must report progress every 5 minutes; if silent >10 min, surface the delay to the user
- Before enabling feature flags in production, verify data backfill has completed

## Quick Start

- **Architecture & workflows:** [.github/copilot-instructions.md](.github/copilot-instructions.md)
- **Coding standards:** [.github/instructions/](https://github.com/falkcorp/audiobook-organizer/tree/main/.github/instructions/)
- **Prompts:** [.github/prompts/](https://github.com/falkcorp/audiobook-organizer/tree/main/.github/prompts/)
- **Full file index:** [AGENTS.md](AGENTS.md)

## Build & Test Commands

The Go binary embeds the React frontend via `//go:embed web/dist` (build tag
`embed_frontend`). Frontend must be built first — use `make` for everything.

```bash
make build           # Full build: npm install + npm run build + go build (embedded UI)
make build-api       # Backend only, no frontend (quick iteration)
make run             # Full build then serve
make run-api         # API-only build then serve
make test            # Go backend tests
make test-all        # Backend + frontend tests
make test-e2e        # Playwright E2E tests
make ci              # Fast CI: mocks/staticcheck/short tests + 30% coverage gate (coverage-check-short)
make web-dev         # Vite dev server (frontend only)
make help            # All targets
```

> **Note:** `go.mod` says `go 1.27.0` and every build path pins `go1.27.5` (`Makefile`, `.envrc`, both Dockerfiles, CI `go-version`). When upgrading, move them together — `.standards/instructions/go.md` lists every copy of the pin.

## Setup: Git Pre-Commit Hook & Credentials Management

### Pre-Commit Hook (One-Time Setup)

Protect against accidentally committing auth credentials:

```bash
bash scripts/setup-git-hooks.sh
```

This installs a pre-commit hook that blocks commits of:
- `.api-token` — shared API key across worktrees (created by `server-bootstrap` skill)
- `.bootstrap-token` — temporary bootstrap auth token
- `.claude/.credentials/` — per-worktree usernames/passwords

### Per-Worktree Credentials

Each worktree can have its own credentials (username/password) for isolated access:

```bash
# Create credentials for current branch (auto-generates username from branch name)
./scripts/manage-credentials.sh create

# Create for a specific branch
./scripts/manage-credentials.sh create fix-auth

# List all stored credentials
./scripts/manage-credentials.sh list

# Get credentials for current branch
./scripts/manage-credentials.sh get

# Show how to use in curl
./scripts/manage-credentials.sh use

# Delete credentials
./scripts/manage-credentials.sh delete

# Clean up all credentials
./scripts/manage-credentials.sh cleanup
```

Credentials are stored in `.claude/.credentials/<branch-name>.json` and are .gitignored.
Username auto-generates from branch name (e.g., `fix-auth` → `claude_fix_auth`). Password is generated once and stored securely.

## Workflow Discipline

- ALWAYS use a git worktree for refactors and multi-PR work; never commit directly to main in the primary working tree. Check `git worktree list` first; if in the main checkout, create `git worktree add ../<repo>-<branch> -b <branch>` and confirm the path back before any edits.
- ALWAYS present a written plan (in `PLAN.md` at the worktree root) covering goal / files to change / ordered steps / test strategy / rollback BEFORE exploring code or making edits. STOP and wait for explicit approval.
- Before running any multi-step build, deploy, or reset sequence, run `grep -E '^[a-z-]+:' Makefile Makefile.local 2>/dev/null` to list targets. Prefer an existing target over manual commands, and state which target is being used and why.
- For ≥3 mechanically-similar refactor tasks, use the `/parallel-sweep` slash command — it handles worktree-per-task isolation, autonomous PR + admin-merge with the local-`make ci` gate, sibling-rebase loop with Sonnet/Opus conflict resolvers, and resume across usage limits. Spec: [`docs/superpowers/specs/parallel-sweep.md`](docs/superpowers/specs/parallel-sweep.md).
- For any design doc, plan, or review longer than ~300 lines, write it to a file under `docs/` (shared) or `.claude/notes/` (scratch) and respond with just a summary + file path. Do NOT inline long content in chat.
- For parallel investigation: use read-only agents first, present findings, await implementation approval before any agent edits files.

## Prompts & Patterns

Use these verbatim to enforce the above disciplines in new sessions:

**Pre-deploy check:**
> Before we deploy, run a pre-deploy check: (1) list all feature flags being enabled in this PR, (2) for each, verify the underlying data source is populated in prod, (3) grep for `//go:embed` in changed files and confirm those files exist in the build context, (4) run the build locally end-to-end. Report findings before I approve deploy.

**Plan-first gate:**
> Before touching any files, produce a written plan with: (1) goal, (2) files you'll change, (3) order of operations, (4) test/verification strategy, (5) rollback plan. Write it to a markdown file and wait for my approval. Do NOT read code beyond what's needed to draft the plan.

**Status reporting:**
> From now on, every status update must end with three lines: 'COMPLETED: \<count\> - \<list\>', 'REMAINING: \<count\> - \<list\>', 'BLOCKED: \<count\> - \<list\>'. Never use words like 'all done', 'complete', or 'finished' without a number backing them up.

**Read-only parallel investigation:**
> Use 3 parallel agents to investigate (read-only) the call sites of \<X\> across the codebase. Each agent reports findings. Do NOT edit. I will review the findings before authorizing implementation.

## GitHub Operations

- Do NOT push workflow file changes via the MCP contents API — it has caused file corruption. Use git push instead.
- Pin all GitHub Action references to SHAs, not tags.
- Prefer HTTPS remotes over SSH if SSH key issues arise.

## Quick Fix Workflow

When making small fixes while another Claude process is working on main, use this
workflow to avoid conflicts. Do not ask for confirmation at each step — run through
the entire sequence:

1. `git checkout -b fix/<description>` (from main)
2. Make the fix, commit with conventional commit message
3. `git push -u origin fix/<description>`
4. `gh pr create --title "..." --body "..."`
5. `gh pr merge <number> --rebase` (this repo uses rebase/FF only, no squash)
6. `git checkout main && git pull`
7. Update the worktree: `cd <worktree> && git fetch origin main && git rebase origin/main`

## Critical Rules

1. **Git:** Use MCP GitHub tools first. Native git as fallback. Conventional commits mandatory.
2. **File headers:** `file` and `guid` only; no `version` or `last-edited` lines (see "File Headers — `file` and `guid` Only").
3. **Docs:** Edit files directly. No legacy doc-update scripts.
4. **Scripts:** Python for anything non-trivial. Shell only for simple ops under 20 lines.

## Post-Task Hygiene

- After completing any feature/fix: update CHANGELOG, update TODO, **and check the
  executive-summary criteria** (`docs/process/executive-summaries.md`), then commit before
  moving on. Do all three together — don't treat the executive summary as a separate,
  deferrable step.
- **Why a third check, not just two:** CHANGELOG and TODO are written for engineers — file
  paths, function names, PR numbers. Most users find that gibberish. The executive summary
  (`docs/executive-summaries/`) is the one written for them: plain language, no jargon, what
  changed and why it mattered. A data-loss fix isn't done, from a user's point of view, until
  that's updated too.
- The criteria (full list in `docs/process/executive-summaries.md`): it fixes something that
  could have silently caused data loss or corruption; it spans multiple files/PRs or one PR
  with a wide blast radius; it closes out a tracked set of issues; or the user signed off on a
  multi-step plan that got executed to completion. If it qualifies, add a dated
  `docs/executive-summaries/YYYY-MM-DD-<topic>-executive-summary.md` in the SAME PR as the
  CHANGELOG/TODO edit — not a follow-up PR, not "later." At month end the month's dated files
  are combined into one `YYYY-MM-executive-summary.md` and the dated files are deleted (see
  `docs/process/executive-summaries.md`). If it doesn't qualify (a typo fix, a single small
  change), skip it — that's what CHANGELOG/TODO are for.
- **If the work had a `todo.d` fragment, "update TODO" means grepping `TODO.md`, not just
  filing another fragment.** A fragment can be **assembled between** the PR that files it
  and the PR that finishes it: `scripts/assemble_todo.py` runs daily and `git rm`s each
  fragment as it folds it into `TODO.md`. So before merging, grep `TODO.md` for the
  fragment's title or text and check the entry off by hand if assembly got there first.
  Your PR's own deletion of the fragment proves nothing — the collector always deletes on
  fold-in, so a missing fragment looks the same whether the task was assembled or never
  existed. Hit for real on 2026-08-10: #2272 filed it, the collect job folded it in 26
  minutes later, #2273 did the work, and the stale unchecked entry was cleaned up by hand
  in #2274. Details in `todo.d/README.md`.
- When editing release notes, PREPEND to existing auto-generated content; never replace the body wholesale.


## 📝 Changelog & TODO — Use the Fragment System (MANDATORY)

**Do not hand-edit `CHANGELOG.md`, and do not add new tasks straight into the
`TODO.md` inbox.** Both files are assembled from per-change fragments so that
parallel PRs never collide on them.

- **`CHANGELOG.md` is assembled, not hand-edited.** Add a fragment under
  `changelog.d/` (run `scriv create`, or write the Markdown file by hand). The
  fragments are folded into `CHANGELOG.md` at release time by `scriv`, and a CI
  check (`changelog-check.yml`) requires one on each PR. See `changelog.d/README.md`.
- **New `TODO.md` tasks are added via fragments.** Drop a Markdown fragment in
  `todo.d/` (see `todo.d/README.md`) instead of editing the `## 📥 Inbox`
  section. `scripts/assemble_todo.py` folds fragments in daily. This is
  **add-only**: checking a task off or removing it is a normal direct edit of
  `TODO.md`.
- **⚠️ Fragments in `todo.d/` and `changelog.d/` are EXEMPT from the file-header
  rule above — give them no `file`/`guid` header.** Their
  bodies are folded into the assembled document verbatim, so a header does not
  stay in the fragment: it lands in the middle of `TODO.md` as four lines of
  comment noise. This exemption was documented only in `todo.d/README.md` until
  2026-08-10, and 74 headers leaked in from contributors correctly following the
  global "every Markdown file needs a header" rule and never seeing the
  exception. `assemble_todo.py` now strips them on collect and `ci.yml`'s
  `TODO Fragment Headers` job fails a PR that reintroduces one, so this is now
  three layers deep — but write fragments headerless anyway.
