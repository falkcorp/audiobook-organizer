<!-- file: docs/agent-tasks/HANDOFF.md -->
<!-- guid: cbfb7a34-5852-4339-a295-670efe7e586e -->

# Outside-AI handoff: start here

This is the entry point for an AI agent working this repo from a fresh clone on
another machine. It has everything you need: how to set up, the rules that are
not negotiable, and every outstanding task in priority order, each linked to a
self-contained task file. Claude (the owner's main assistant) reviews and fixes
up your PRs after they land.

Last refreshed 2026-12-29 (rows 33a-33m added for the MCP server; 2026-12-21: rows 30a-30c added for the author-books index; 2026-12-20: rows 27a-27h added for the unified review queue; rows 26a-26e added for running jobs beside the scan; rows 25a-25f added for restore points; rows 23-24 added for the legacy code left after the core transition; 2026-12-19: prod facts for rows 7, 8, 15, 18a added; rows 1-6e and 9-13 done;
next up is the P1 rows of [`finish-2026-12/`](finish-2026-12/README.md)). When a
task here is done, check it off in this file as part of the same PR.

**Model column:** the weakest model that should take the row. Haiku = mechanical, every
file named; Sonnet = one area, some judgement; Opus = crosses core and books or needs a
design choice. "Claude" = needs production access or the owner, not for an outside AI.

**Resuming after an interruption (usage limit, crash):** run
`gh pr list --author @me --state open` and `git branch -r --list 'origin/agent/*'`
first. Finish or close any open PR of yours before starting a new row, and don't
recreate work that already merged: grep `git log origin/main` for the row's task file.

## 1. Setup

```bash
git clone --recurse-submodules https://github.com/falkcorp/audiobook-organizer.git
cd audiobook-organizer
bash scripts/setup-git-hooks.sh        # blocks committing tokens/credentials
```

- **Go:** the toolchain pin is `go1.27.5` (`GOTOOLCHAIN` in the `Makefile`). With
  any Go ≥ 1.21 installed, the pin is downloaded automatically.
- **Node:** 22+ for `web/`. Install with `make web-deps` only, never a bare `npm ci`:
  `web/` depends on `core/web`'s packages via `file:`, and those must be built first.
- **`.standards/`** is a submodule. If it's empty, run `git submodule update --init`.
- **Read before your first task:** `CLAUDE.md` (mandatory rules), then the task file.
  `AGENTS.md` indexes the rest of the instructions.
- **Never run `go work init`.** It breaks the build (`ambiguous import` on genproto).

## 2. Build and test

```bash
make build-api        # backend only, fastest
make build            # web + backend with embedded UI
make test             # Go tests (+ schedule parity oracle)
make web-test         # frontend unit tests
make test-e2e         # Playwright
make ci               # the local CI gate: mocks, staticcheck, guards, short tests, coverage
```

Run the narrowest tests that cover your change while you work. Run the guards
your change can trip before you open the PR:

| Guard | Trips when | Fix |
| --- | --- | --- |
| Deadcode ratchet (`make lint-deadcode-ratchet`) | a production func becomes unreachable | delete it; **never** hand-edit `scripts/deadcode-baseline.txt` |
| `make mocks-check` | an interface in `.mockery.yaml` changed | `make mocks` |
| `make sdkguard` | `pkg/plugin/sdk` imports change | `go run ./tools/cmd/sdkguard/main.go -update` if intended |
| `internal/arch` tests | package added or removed (`layerOf`) | update the layer table |
| `check-commits-build` (CI) | any commit in the PR doesn't build | keep every commit building |
| `make -C core ci-gates` | anything under `core/` (incl. `coredoc-gate`) | `make -C core coredoc` and commit |

Known failures that also fail on main when run as root (ignore them):
`TestOfflineWritesRefuseANonOwner`, restoreswap `TestStageRefusals`,
storage `TestSwapLockNonOwnerChangesNothing`, and the Python
`test_install_helpers` / `test_owner_scripts` / `test_rollback_helper`.

## 3. Rules (from `CLAUDE.md` and the owner, short form)

1. **One worktree and one branch per task:**
   `git worktree add ../audiobook-organizer-<topic> -b agent/<topic> origin/main`.
   Never commit to `main`. Start branch names with `agent/` so they're easy to find.
2. **File headers:** new files get `<!-- file: path -->` + `<!-- guid: <fresh lowercase uuid> -->`
   (or the language's comment form). No `version` or `last-edited` lines, ever.
3. **Changelog and TODO are fragments.** Add a **headerless** file to `changelog.d/`
   (every PR; CI checks it). Add new TODO items as a **headerless** file in `todo.d/`.
   Never hand-edit `CHANGELOG.md`. Checking an item off in `TODO.md` is a direct edit.
4. **Commits:** conventional commits (`.standards/instructions/commit-messages.md`),
   e.g. `fix(metadata): ...`.
5. **Concurrency:** loops over the whole library use a bounded worker pool
   (CLAUDE.md "Concurrency"). `registry.RunItems` is sequential unless you set `Concurrency`.
6. **Fix it right:** stay in the task's scope, but within it make the correct fix,
   not the smallest one. If a comment says something must stay wide or must exist,
   verify the claim.
7. **Review the design adversarially before you build** (owner's standing ask).
   Look for holes in the task file's plan. Fix them, and list what you changed and
   why in the PR description.
8. **`core/` is becoming its own repo (mediacore).** Don't make `core/` import books
   code, and keep anything added to `core/` app-neutral.
9. **Respect a task file's "do not edit these files" list.** Another agent owns those files.

## 4. PRs and merging

- Open the PR **ready for review**, not as a draft. Fill in `.github/PULL_REQUEST_TEMPLATE.md`.
  Start the body with:

  ```markdown
  _Requested by **Johnathan** · written by <your tool/model name>_
  Task: docs/agent-tasks/<path-to-task-file>.md
  ```

  Assign `jdfalk`.
- **Merge:** the owner's rule is to admin-merge right away with a rebase merge, then fix
  forward from the CI that runs on `main`. Don't sit waiting on green checks.

  ```bash
  gh pr merge <N> --rebase --admin
  ```

  Then watch the `main` CI run for your commit, and fix any red you caused in a
  follow-up PR **before you start the next row**. On 2026-12-17, #5420/#5421 were
  merged without that check and left `main` red in four places (an unclassified route
  in `credential_routes_test.go`, the `enqueueSites` count in `internal/arch`, the
  serialised-parents table in `internal/books/tasks_person_children_test.go`, and a
  Library-page crash in Vitest), which #5424 fixed. Those three Go lists are
  hand-kept: adding a route, an `rc.Enqueue` site, or a kind with `Enqueues` means
  updating them in the same PR. A rebase merge fails if your branch has merge commits, so keep it linear
  (`git rebase origin/main`, never `git merge`).
- **Exception: don't merge, leave it ready and say why in the PR, if the change:**
  - adds a storage migration step or otherwise raises a store level. Prod's deploy gate
    refuses such a tree until it has passed a prod-copy rehearsal, and that would block
    the nightly deploy for everyone.
  - deletes or rewrites data on existing installs (a backfill that changes rows, a purge).
  - edits `.github/workflows/` in a way that changes which checks are required.
- **What merging means:** prod auto-deploys `main` nightly (09:00 UTC) from the nightly
  track. What you merge today runs on the owner's library tomorrow, so test like it.
- After the merge, remove your worktree (`git worktree remove ...; git worktree prune`).

## 5. Never do these (owner or Claude only)

- Deploy, cut a release, push a tag, or dispatch `release-prod.yml`.
- Touch the servers (build hosts, swarm, Woodpecker) or anything in `jdfalk/infra-docs`.
- Run anything that writes to the production library or its database.
- Edit repo rulesets or branch protection.
- Trash or merge duplicate books. The dedup process compares copies first; never shortcut it.

## 6. Outstanding tasks, in priority order

Pick from the top. Tasks in the same tier with no shared files can run in parallel.
Each file is self-contained: it says which files it owns, how to verify, and what not to do.

### P1: the owner's current asks (2026-12-16)

| # | Task | File | Notes |
| --- | --- | --- | --- |
| 1 | [x] Jobs that run with no logs or notices (incl. `memdb.build`); verify the hidden-system-jobs + admin cancel API that already landed | [prod-log-fixes-2026-12/TASK-01](prod-log-fixes-2026-12/TASK-01-job-logs-and-notices.md) | Evidence: [INVENTORY.md](prod-log-fixes-2026-12/INVENTORY.md); index: [README](prod-log-fixes-2026-12/README.md) |
| 2 | [x] Auto-organize fails every run | [prod-log-fixes-2026-12/TASK-03](prod-log-fixes-2026-12/TASK-03-auto-organize-fails-every-run.md) | |
| 3 | [x] Activity op lookup logged as failure when the request is canceled | [prod-log-fixes-2026-12/TASK-02](prod-log-fixes-2026-12/TASK-02-activity-op-lookup-canceled.md) | |
| 4 | [x] Nightly automatic stale-candidate refetch + lift the 200-book metadata-upgrade cap | [metadata-refresh/TASK-01](metadata-refresh/TASK-01-nightly-stale-refetch-and-upgrade-cap.md) | Has a do-not-edit file list |
| 5a | [x] Library scan split: pending-files store | [library-scan-split/TASK-01](library-scan-split/TASK-01-pending-store.md) | Read [README](library-scan-split/README.md) first (design, 12 known holes). No deps |
| 5b | [x] Library scan split: deep-process kind | [library-scan-split/TASK-02](library-scan-split/TASK-02-deep-process-kind.md) | Needs 5a merged |
| 5c | [x] Library scan split: fast scan | [library-scan-split/TASK-03](library-scan-split/TASK-03-fast-scan.md) | Needs 5a + 5b merged |
| 5d | [x] Library scan split: pending list in the Library page (P2) | [library-scan-split/TASK-04](library-scan-split/TASK-04-library-pending-ui.md) | Needs 5a; can run beside 5b/5c |
| 6a | [x] Save-first apply: a real "needs write-back" flag (#5425) | [save-first-apply/TASK-01](save-first-apply/TASK-01-writeback-flag.md) | Read [README](save-first-apply/README.md) first. No deps; parallel with 6c |
| 6b | [x] Save-first apply: two-phase batch apply (save all, then write files) in one job | [save-first-apply/TASK-02](save-first-apply/TASK-02-two-phase-batch-apply.md) | No deps (uses 6a's flag if merged); not at the same time as 6d |
| 6c | [x] Save-first apply: result toast when a review-page Apply finishes | [save-first-apply/TASK-03](save-first-apply/TASK-03-apply-result-toast.md) | No deps |
| 6d | [x] Save-first apply: nightly write-back sweep | [save-first-apply/TASK-04](save-first-apply/TASK-04-nightly-writeback-sweep.md) | Merged in #5431. Scheduled runs can rewrite tags and rename files on existing installs. |
| 6e | [x] Save-first apply: an owner-picked match replaces a junk main author (**Opus**) | [save-first-apply/TASK-05](save-first-apply/TASK-05-owner-pick-replaces-junk-author.md) | No deps. Owner decision recorded in the file |

### P1 (2026-12-18): finish the December work

Index and shared start block: [finish-2026-12/README.md](finish-2026-12/README.md).

| # | Task | Model | File | Notes |
| --- | --- | --- | --- | --- |
| 14 | [x] ASIN backfill after an apply is refused by core's permission check (new held kind `books.metafetch.asin-backfill-books`) | Opus | [finish-2026-12/TASK-01](finish-2026-12/TASK-01-asin-followon-refused.md) | No deps |
| 15 | [x] Bulk apply saved metadata but some books' tags weren't written | Sonnet | [finish-2026-12/TASK-02](finish-2026-12/TASK-02-bulk-apply-writeback-failures.md) | Part A done 2026-12-19: all 10 were retired books; see the file |
| 22 | [x] Backfill Audible author ids onto author records from the cached catalog states (preview first); credits already match by them | Sonnet | [finish-2026-12/TASK-09](finish-2026-12/TASK-09-author-asin-backfill.md) | Store + matching merged first; don't touch the credits backfill |

### P1 (2026-12-19): remove iTunes support

Owner: "Stop caring about iTunes and rip all of the iTunes code out." Read the
[plan](../plans/2026-12-remove-itunes.md) and the [index](remove-itunes/README.md) first:
the phase order keeps books whose only copy is in `books/itunes/**` from being lost.

| # | Task | Model | File | Notes |
| --- | --- | --- | --- | --- |
| 19 | [x] Clone iTunes-only books into the library on prod, then a disk census | Claude | [remove-itunes/TASK-01](remove-itunes/TASK-01-clone-itunes-only-books.md) | 49 cloned 2026-12-19; census left ~1,136 books for 19g |
| 19g | [x] Extend the clone op to the ~1,136 iTunes-only books it skips (any state, no group, existing destination) | Opus | [remove-itunes/TASK-01b](remove-itunes/TASK-01b-clone-remaining-itunes-only-books.md) | Prod applied 2026-12-20: 801 cloned; census 0 at-risk except 10 `owner_manual_only` groups (owner's call; see TASK-01) |
| 19a | [x] Remove the iTunes features in Go (kinds, routes, importer, ITL code) | Opus | [remove-itunes/TASK-02a](remove-itunes/TASK-02a-retire-itunes-kinds-and-routes.md) | Go tools that imported the parser also removed here. |
| 19b | [x] Remove the iTunes UI | Sonnet | [remove-itunes/TASK-02b](remove-itunes/TASK-02b-remove-itunes-web-ui.md) | No deps; beside 19a |
| 19c | [x] Retire the `itunes.*` config keys (accepted and ignored, never deleted) | Opus | [remove-itunes/TASK-02c](remove-itunes/TASK-02c-retire-itunes-config.md) | After 19a |
| 19d | [x] Remove iTunes tools, e2e specs, testdata | Haiku | [remove-itunes/TASK-02d](remove-itunes/TASK-02d-remove-itunes-tools-and-tests.md) | After 19a, 19b |
| 19e | Lift the iTunes guards. **Part done 2026-12-29:** the seven fixers that write only database details; the guards that protect files stay | Opus | [remove-itunes/TASK-03](remove-itunes/TASK-03-lift-itunes-guards.md) | **The rest not before the census shows 0 at-risk books.** 2026-12-29: 182 live books have their only audio there, 213 more only a partial copy elsewhere |
| 19f | Last iTunes code cleanup (**part done 2026-12-29:** relink jobs, iTunes remote-control tool, unused store methods); stored iTunes data on books is **kept** (owner 2026-12-19), no migration | Opus | [remove-itunes/TASK-04](remove-itunes/TASK-04-drop-itunes-data.md) | After 19e deploys |

### P1 (2026-12-20): restore points instead of pre-write archives

Owner's ask: one cheap restore point per write run, with a restore offer on a big failure,
instead of 18 GB database archives on the write path. Step 0 (drop the pre-organize
archive) is PR #5487. Read [restore-points/README](restore-points/README.md) first.

| # | Task | Model | File | Notes |
| --- | --- | --- | --- | --- |
| 25a | [x] Core restore points: take, release, list, retention, free-space guard | Opus | [restore-points/TASK-01](restore-points/TASK-01-core-restore-points.md) | No deps |
| 25b | [x] Core: stage an online restore from a restore point | Opus | [restore-points/TASK-02](restore-points/TASK-02-stage-restore-from-point.md) | After 25a |
| 25c | [x] Books: each write run takes one point; one per scan run | Opus | [restore-points/TASK-03](restore-points/TASK-03-write-runs-take-points.md) | After 25a; beside 25b |
| 25d | [x] Big-failure threshold, restore offer, file revert before DB restore | Opus | [restore-points/TASK-04](restore-points/TASK-04-failure-restore-offer.md) | After 25b + 25c |
| 25e | [x] Web "Restore to before this run" action | Sonnet | [restore-points/TASK-05](restore-points/TASK-05-web-restore-action.md) | Built against 25d's real routes: Activity run detail and bell row action; failure list shows journal row ids (the route returns ids, not paths) |
| 25f | [x] Rehearsal on a prod clone | Claude | [restore-points/TASK-06](restore-points/TASK-06-rehearsal.md) | Done 2026-12-30: all rows and 32 moved files came back; the offer took 8 min to open on 59,789 runs, 19 s since #6115. Not covered: the owner sign-in check |

### P1 (2026-12-20): let jobs run beside the library scan

Owner's ask: while scan batches drain, other book-writing jobs run on the books the
current batch isn't processing. Turn-taking between batches already landed (chained
batches queue at low priority). Read [scan-side-by-side/README](scan-side-by-side/README.md) first.

| # | Task | Model | File | Notes |
| --- | --- | --- | --- | --- |
| 26a | [x] Core: per-item writes; runs hold their ID subjects as ref locks | Opus | [scan-side-by-side/TASK-01](scan-side-by-side/TASK-01-core-per-item-writes.md) | Done in #5526 |
| 26b | [x] Scan batches lock every existing book and author/series name they write | Opus | [scan-side-by-side/TASK-02](scan-side-by-side/TASK-02-scan-locks-what-it-writes.md) | Already true: the scanner's per-book scan lock and the store's name locks cover it (see the file); no code |
| 26c | [x] Credits backfill: dispatches beside the scan, parks its batches for the apply | Opus | [scan-side-by-side/TASK-03](scan-side-by-side/TASK-03-credits-backfill-per-book.md) | Done 2026-12-20: per-book ref per write + PerItem(books); a live apply also stands down books.library.scan-process (see the file for why, and the fuller fix left) |
| 26d | [x] Bulk metadata apply: per-book items, opts in | Opus | [scan-side-by-side/TASK-04](scan-side-by-side/TASK-04-bulk-apply-per-book.md) | Done 2026-12-20 (core ref + scan lock per book and version group) |
| 26f | [x] Dedup merge job: per-merge locks, opts in | Opus | [scan-side-by-side/TASK-06](scan-side-by-side/TASK-06-dedup-merge-per-item.md) | Done 2026-12-20 (core ref + scan lock per merge, pair or cluster plus version groups) |
| 26e | Prod check | Claude | [scan-side-by-side/TASK-05](scan-side-by-side/TASK-05-prod-check.md) | After all deploy |

### P1 (2026-12-20): one review queue for everything, metadata apply first

Owner's ask: the default review queue shows everything that needs him (metadata applies,
dupe merges, other review items, job outcomes), one section per type, desktop and phone;
the separate Dedup and Metadata tabs are gone since 2026-12-30. Read
[unified-review-queue/README](unified-review-queue/README.md) and the
[design](../plans/2026-12-20-unified-review-queue.md) first (§9 lists what was
built differently). All of 27a-27h are done; the Duplicates section is on for CERTAIN pairs.

| # | Task | Model | File | Notes |
| --- | --- | --- | --- | --- |
| 27a | [x] `GET /review/summary`: Metadata, Needs attention, Folder groups counts | Opus | [unified-review-queue/TASK-01](unified-review-queue/TASK-01-summary-route.md) | No deps |
| 27b | [x] Shared inbox kit + Metadata section (one card for phone and desktop) | Sonnet | [unified-review-queue/TASK-02](unified-review-queue/TASK-02-shared-inbox-metadata.md) | After phone apply PR; stub 27a |
| 27c | [x] Desktop "All" lane as default, phone Review tab = queue, badges | Sonnet | [unified-review-queue/TASK-03](unified-review-queue/TASK-03-desktop-and-phone-shells.md) | After 27a + 27b |
| 27d | [x] Metadata "Apply all ready (N)" | Sonnet | [unified-review-queue/TASK-04](unified-review-queue/TASK-04-apply-all-ready.md) | After 27c; owner D4 |
| 27e | [x] Needs-attention + Folder-group sections | Sonnet | [unified-review-queue/TASK-05](unified-review-queue/TASK-05-attention-and-regroup-cards.md) | After 27c |
| 27f | [x] Authors & series + Repairs sections | Sonnet | [unified-review-queue/TASK-06](unified-review-queue/TASK-06-authors-repairs-sources.md) | After 27c; beside 27e |
| 27g | [x] Duplicates section behind a setting | Opus | [unified-review-queue/TASK-07](unified-review-queue/TASK-07-dupes-source.md) | After 27c and the dupes fix |
| 27h | [x] Prod check, dupes switch-on, drop the separate review tabs | Claude | [unified-review-queue/TASK-08](unified-review-queue/TASK-08-prod-check.md) | After all deploy |

### P1: review and library usability (2026-12-21)

Owner: the review pages lack common actions. Evaluation and fix list in
[the plan](../plans/2026-12-21-review-and-library-usability.md); rows 1-10 were done by
Claude directly. This is the one large item.

| # | Task | Model | File | Notes |
| --- | --- | --- | --- | --- |
| 28a | [x] Search once for a whole series, assign the volumes | Opus | [review-usability/TASK-01](review-usability/TASK-01-series-search.md) | No deps |

### P1 (2026-12-21): make the author-books index trustworthy

The credits backfill ran on prod 2026-12-21 and wrote only 6 books: the ~3,900 books
that keep the author index untrusted are combined authors and author conflicts it files
to review by design. Read [author-index/README](author-index/README.md) first; it holds
the default "which author wins" rule (Audible author id, then the applied metadata
match, then the file tag; ties are held).

| # | Task | Model | File | Notes |
| --- | --- | --- | --- | --- |
| 30a | [x] Combined-author fixer: settle the held books from applied metadata | Opus | [author-index/TASK-01](author-index/TASK-01-combined-author-leftovers.md) | No deps; beside 30b |
| 30b | [x] Fix authors: extend author-id-repair (dangling, tombstoned) and add one member for the rest (snapshot conflict, not primary, duplicate name) | Opus | [author-index/TASK-02](author-index/TASK-02-author-conflict-resolver.md) | No deps; skips combined books (30a) |
| 30c | [x] Prod run of both fixers, index confirmed trusted (2026-12-27; result in the file) | Claude | [author-index/TASK-03](author-index/TASK-03-prod-run.md) | After 30a + 30b deploy |

Author, narrator and publisher dupes (owner ask 2026-12-21). Read
[contributor-dupes/README](contributor-dupes/README.md) first. The author dupes page
already exists (Review → Authors); PR #5613 made the scan fill it.

| # | Task | Model | File | Notes |
| --- | --- | --- | --- | --- |
| 32a | [x] Narrator dupes: finder, merge with undo, Narrators view in the Authors lane (PR #5616). Matcher tightened and combined-name split fixed 2026-12-22 (`books.maintenance.split-joined-narrators`, in the Authors fix group, undoable); the approved 29 merges and the 41-book split ran on prod 2026-12-22 | Opus | [contributor-dupes/TASK-01](contributor-dupes/TASK-01-narrator-dupes.md) | No deps |
| 32b | [x] Author dupes list: keep combined/junk names out of person groups, fold accents and initials | Sonnet | [contributor-dupes/TASK-02](contributor-dupes/TASK-02-author-dupe-list-quality.md) | No deps; beside 32a |
| 32c | [x] Publishers: one record per publisher that owns every spelling, merge with undo, Publishers view in the Authors lane. Built 2026-12-22 (decision: docs/decisions/2026-12-22-publisher-records.md). The approved 112 merges ran on prod 2026-12-22 | Opus | [contributor-dupes/TASK-03](contributor-dupes/TASK-03-publisher-variants.md) | After 32a |

### P1 (2026-12-21): every job runs beside every other job

Owner's ask: all jobs, the scan included, run at once when they touch different books,
with an atomic per-book lock so two fixers never race on one book. Helper
`internal/booklock` and the guard `internal/books/book_lock_guard_test.go` landed with
this section. Read [every-job-beside-scan/README](every-job-beside-scan/README.md) first.

| # | Task | Model | File | Notes |
| --- | --- | --- | --- | --- |
| 31a | [x] Repairs engine: lock each row's books, refuse writes to unlocked books (26 kinds) | Opus | [every-job-beside-scan/TASK-01](every-job-beside-scan/TASK-01-repairs-engine.md) | One engine change covers all fixers |
| 31b | [x] Maintenance kinds per book (77 kinds: 71 converted, 6 whole-library kinds kept in the guard table with their reasons) | Opus | [every-job-beside-scan/TASK-02](every-job-beside-scan/TASK-02-maintenance-kinds.md) | Split by kind group file, 10-15 kinds a PR |
| 31c | [x] Dedup, AcoustID, Deluge kinds per book (17) | Opus | [every-job-beside-scan/TASK-03](every-job-beside-scan/TASK-03-dedup-acoustid-deluge.md) | `check-book` first |
| 31d | [x] Library, metadata and the rest (27) | Opus | [every-job-beside-scan/TASK-04](every-job-beside-scan/TASK-04-library-metadata-other.md) | 23 converted; library.import, operations.revert, folder-auto-scan keep their rows with reasons |
| 31e | Prod check | Claude | [every-job-beside-scan/TASK-05](every-job-beside-scan/TASK-05-prod-check.md) | After each deploy |
| 31f | Scan batch loads only its own folders' scan cache (~70 s of every ~90 s batch today) | Opus | [every-job-beside-scan/TASK-06](every-job-beside-scan/TASK-06-batch-scan-cache.md) | Per-run cache on ctx; never touch the global one |

### P2: production log cleanups and post-R4 follow-ups

| # | Task | File |
| --- | --- | --- |
| 7 | [x] **Sonnet.** Prod check done 2026-12-19 ("Step 4 findings" in the file). The 74 refused owner picks are covered by PR #5475 (2026-12-20, re-landed in 4fa7573, v0.235.41+): any seen owner-review pin now lifts transcript identity_stale, so the planned Opus loosening is not needed ("Superseded" in the file). The author-index credits backfill ran 2026-12-21 (6 written); the rest was rows 30a-30c, done 2026-12-27 | [prod-log-fixes-2026-12/TASK-06](prod-log-fixes-2026-12/TASK-06-small-log-fixes.md) |
| 8 | [x] **Sonnet.** Prod check done 2026-12-19 ("Production findings" in the file): ~20k stale `needs_rescan` book folders per daily scan, now also ERROR in `fast_scan.go`. Do steps 1-3 of that section | [prod-log-fixes-2026-12/TASK-04](prod-log-fixes-2026-12/TASK-04-missing-scan-folder.md) |
| 16 | [x] **Sonnet.** Deep scan progress counts every pending file, not one batch | [finish-2026-12/TASK-03](finish-2026-12/TASK-03-scan-progress-total.md) |
| 17 | [x] **Opus.** Releases collect `changelog.d/` again. Merged as #5733; first ran on stable v0.235.221, 2026-12-29 | [finish-2026-12/TASK-04](finish-2026-12/TASK-04-changelog-on-release.md) |
| 9 | [x] Scanner log noise | [prod-log-fixes-2026-12/TASK-05](prod-log-fixes-2026-12/TASK-05-scanner-log-noise.md) |
| 10 | [x] Remove the dead `isSecret` parameter from `SetSetting` (~95 files, mechanical) | [post-r4/TASK-01](post-r4/TASK-01-retire-setsetting-issecret.md) |
| 11 | [x] Web shell follow-ups: unwritten F9-03 spec tests, duplicate SSE stream, `theme.ts`, connection chip | [post-r4/TASK-02](post-r4/TASK-02-f9-shell-followups.md) |
| 12 | [x] Port the first-boot "no catch-up storm" scheduler test onto the R2 fixture | [post-r4/TASK-03](post-r4/TASK-03-no-catchup-storm-port.md) |
| 12a | [x] Merge-chapter repair: close the title-guard gaps (junk titles, subtitle-only overlap); plan an audio hash for retagged copies | [post-r4/TASK-05](post-r4/TASK-05-fragment-fixer-guard-gaps.md) |
| 29 | [x] **Sonnet. P2.** Every finished job says what it did: add summaries to the ~70 job definitions that still show a bare "success" (mechanism from #5560/#5563) | [job-summaries/TASK-01](job-summaries/TASK-01-summaries-for-no-result-kinds.md) |
| 23 | [x] **Opus. P2.** Remove the legacy sign-in code the identity flip left (`internal/legacyoauth`, the `legacyauth` adapter, dead account routes and gates, the second Access verifier). Keep Audiobookshelf sign-in working | [post-r4/TASK-07](post-r4/TASK-07-remove-legacy-sign-in.md) |

### P2 (2026-12-29): an MCP server so AI apps can use the organizer

**Being built by Claude since 2026-12-30** (owner's go); do not start a row here. Read the
[plan](../plans/2026-12-29-mcp-server.md) and the [index](mcp-server/README.md) first.

| # | Task | Model | File | Notes |
| --- | --- | --- | --- | --- |
| 33a (done) | Download your reading history (CSV, JSON) | Sonnet | [mcp-server/TASK-01](mcp-server/TASK-01-reading-history-export.md) | No deps; useful without MCP |
| 33b (done) | Playlist routes check `playlists.create`; viewers get it | Opus | [mcp-server/TASK-02](mcp-server/TASK-02-playlist-permission.md) | No deps |
| 33c (done) | MCP endpoint, tool registry, `whoami`, `find_books`, `get_book` | Opus | [mcp-server/TASK-03](mcp-server/TASK-03-endpoint-and-registry.md) | No deps; off by default |
| 33d | Test the Cloudflare sign-in on a path | Claude | [mcp-server/TASK-04](mcp-server/TASK-04-access-spike.md) | Before 33e |
| 33e | Accept the MCP path's own Access application | Opus | [mcp-server/TASK-05](mcp-server/TASK-05-access-path-audience.md) | After 33c, 33d |
| 33f (done) | The other read tools | Sonnet | [mcp-server/TASK-06](mcp-server/TASK-06-read-tools.md) | After 33a, 33c |
| 33g (done) | Mark books read or unread, with a date | Sonnet | [mcp-server/TASK-07](mcp-server/TASK-07-mark-books.md) | After 33c |
| 33h (done) | Ratings per person, and the rating tool | Opus | [mcp-server/TASK-08](mcp-server/TASK-08-per-user-ratings.md) | Live since 2026-12-31. No old ratings existed, so `maintenance.owner-ratings` had nothing to copy |
| 33i (done) | Playlist tools, dynamic ones included | Sonnet | [mcp-server/TASK-09](mcp-server/TASK-09-playlist-tools.md) | After 33b, 33f |
| 33j (done) | History says who made an edit; book edit tools | Opus | [mcp-server/TASK-10](mcp-server/TASK-10-book-edits.md) | After 33c, 33l |
| 33k (done) | Import tools | Opus | [mcp-server/TASK-11](mcp-server/TASK-11-imports.md) | After 33j |
| 33l (done) | Per-person switches, key presets, setup page | Sonnet | [mcp-server/TASK-12](mcp-server/TASK-12-switches-and-setup.md) | After 33c |
| 33m | Production check | Claude | [mcp-server/TASK-13](mcp-server/TASK-13-prod-check.md) | Look-ups pass, the setting is on; the tools that change something are untried, see Results |

### P3: plans to write (no code until the owner approves)

| # | Task | File |
| --- | --- | --- |
| 13 | [x] Plan the retirement of `pkg/plugin/sdk` (~226 importers) | [post-r4/TASK-04](post-r4/TASK-04-plugin-sdk-migration-plan.md) |
| 24 | [x] **Done 2026-12-29** (issue #5933: planned, approved and built, SDK included). **Opus. P3, low.** Plan (no code) the removal of HEAD's job system that the tasks flip left as a forwarder: `internal/operations/registry`, `internal/scheduler`, `pkg/ops`, `internal/plugins` defs and neighbours. Merge or sequence with the SDK retirement plan; depends on 18i. **Plan** (2026-12-23): [plan](../plans/2026-12-retire-head-job-system.md), owner questions Q1-Q7 at its end; it replaces SDK plan steps 3-4 and proposes a new row for the `opv2:`/`opv3:` store code, which 18i did not cover | [post-r4/TASK-06](post-r4/TASK-06-retire-head-job-system.md) |
| 18 | [x] **Opus.** Plan: move per-run side records onto core's run storage. Plan written and approved by the owner 2026-12-19 (D1-D3 yes); 18a-18j are unblocked: [plan](../plans/2026-12-side-records-to-core.md) | [finish-2026-12/TASK-08](finish-2026-12/TASK-08-side-records-to-core-plan.md) |
| 18a | [x] **Claude** (prod copy, read-only). Census of side records: [plan, "Census (TASK-08a)"](../plans/2026-12-side-records-to-core.md). Found 4.06 GB of `head-v1-result:` checkpoints no code reads, and 18k | [finish-2026-12/TASK-08a](finish-2026-12/TASK-08a-side-records-census.md) |
| 18b | [x] **Opus.** Core run-record API | [finish-2026-12/TASK-08b](finish-2026-12/TASK-08b-core-run-records-api.md) |
| 18c | [x] **Sonnet.** Review decisions in their own books family | [finish-2026-12/TASK-08c](finish-2026-12/TASK-08c-review-decisions-family.md) |
| 18d | [x] **Sonnet.** Per-book results as core run rows (after 18b, 18c); PR #5501 | [finish-2026-12/TASK-08d](finish-2026-12/TASK-08d-results-on-core-rows.md) |
| 18e | [x] **Sonnet.** Job state as named core checkpoints (after 18b) | [finish-2026-12/TASK-08e](finish-2026-12/TASK-08e-state-on-core-checkpoints.md) |
| 18f | [x] **Sonnet.** Summaries become the run Result | [finish-2026-12/TASK-08f](finish-2026-12/TASK-08f-summaries-as-run-result.md) |
| 18g | [x] **Haiku.** Metadata-upgrade cursor on its own key | [finish-2026-12/TASK-08g](finish-2026-12/TASK-08g-upgrade-cursor-own-key.md) |
| 18h | [x] **Opus.** Rows-by-subject index (dark until 18i's level step calls `RebuildSubjectIndex`): needed per 18a's census (item 4) if v1 results are to count | [finish-2026-12/TASK-08h](finish-2026-12/TASK-08h-rows-by-subject.md) |
| 18i | [x] **Opus.** Convert and retire the families; raises the store level (after 18c-18g deploy) | [finish-2026-12/TASK-08i](finish-2026-12/TASK-08i-retire-side-record-families.md) |
| 18j | [x] **Claude.** Prod-copy rehearsal of 18i, then release. Done 2026-12-20: rehearsal 2 PASS on v0.235.61 (rehearsal 1 found the start-deadline and empty-review-screen defects, fixed by #5519 and #5523); [results](../plans/2026-12-side-records-to-core.md#task-08j-rehearsal-2026-12-20) | [finish-2026-12/TASK-08j](finish-2026-12/TASK-08j-side-records-rehearsal.md) |
| 18k | [x] **Opus.** `metabatch.CandidateFetchOps` merges core and legacy runs for OnlyUnmatched, Resume Review and latest results. Checkpoint-only results remain for 18d/18h. | [plan, "Census (TASK-08a)" item 4](../plans/2026-12-side-records-to-core.md) |

### P4: smaller follow-ups

| # | Task | File |
| --- | --- | --- |
| 19 | [x] **Opus.** Docker image on a stable promotion. Merged as #5825; `:v0.235.221` and `:stable` published 2026-12-29 | [finish-2026-12/TASK-05](finish-2026-12/TASK-05-stable-docker-image.md) |
| 20 | [x] **Opus.** Core's updater follows the channel manifests. Built 2026-12-23 on `agent/updater-channels`: `core/updater/manifest`, `core.updater.channel_manifest_url` (ABO defaults it to the release-channels branch), mandatory SHA-256; merged as #5827 on 2026-12-28 | [finish-2026-12/TASK-06](finish-2026-12/TASK-06-updater-reads-channels.md) |
| 21 | [x] **Opus.** Retire the two Google Books daily-limit settings | [finish-2026-12/TASK-07](finish-2026-12/TASK-07-retire-google-books-rows.md) |

### Backlog: older packages (verify against HEAD before starting any of them)

These briefs were written between July and September 2026. Platform-core has
since moved kinds, config, integrations and the UI onto core, so many file paths
and premises in them are stale and some items are already done. For any brief you
pick: first grep for what it asks you to build. If it already exists, check the
item off instead of rebuilding it. If the code it points at has moved, adapt the
plan, and say so in the PR.

| Package | State | Start with |
| --- | --- | --- |
| [`todo-completion-2026-09/`](todo-completion-2026-09/) | 187 briefs from the 2026-09-10 burndown (risk-ordered) | `FINAL-ANALYSIS-2026-09-10.md`, then `PRIORITY-MATRIX.md` §A rows 1-64 |
| [`abs-sync/`](abs-sync/) | Audiobookshelf sync identity, chapters, progress, bookmarks | `README.md` |
| [`bug-techdebt/`](bug-techdebt/) | 2 of 7 open as of 2026-08 | `README.md` |
| [`ux-small-items/`](ux-small-items/) | TASK-05, TASK-08 had no implementation as of 2026-08 | `README.md` |
| [`dedup-pipeline-hardening/`](dedup-pipeline-hardening/) | code done; operational items left | `README.md`. **Never run a purge or apply on prod.** |
| `TODO.md` | ~960 open items; the Inbox at the top is newest | grep for the area you're in; don't start an item that says "owner decides" |

### Needs the owner first: don't start these

| Item | Waiting on |
| --- | --- |
| mediacore repo split cutover (`docs/specs/platform-core/12-repo-split.md`) | owner claims the npm org; the cutover is done by Claude with the owner |
| `ORGANIZE-OCCUPIED-AND-PATH-OWNER` (TODO.md inbox) | needs a production listing first (Claude), then per-book owner decisions |
| Audio evidence for retagged chapter copies ([post-r4/TASK-05-audio-hash-plan](post-r4/TASK-05-audio-hash-plan.md)) | owner review of the plan |
| `TODO-START-PRECONDITION-UNUSED`, `TODO-R3-HEALTH-ALIAS` (TODO.md inbox) | owner decision; the alias removal also needs a production log check (Claude) |
| Reflink-preserving source plan (owner's branch, kept out of this repo) | owner approval |
| Two pre-rewrite patches (a live-logging sink, offline-restore hooks) kept outside this repo | owner or Claude decides if still wanted; if so, Claude writes a task with the patch attached |
| Infra PRs for the second build host's CI agent and the project dashboard | owner: finish or close (infra work, not in this repo) |
| [`torrent-relocation/`](torrent-relocation/) | TASK-02 is a STOP-FOR-HUMAN Deluge spike |
| [`ai-responses-migration/`](ai-responses-migration/), [`responses-api-migration/`](responses-api-migration/) | explicit hold, not lifted |
| [`community-fingerprint-index/`](community-fingerprint-index/), [`workflow-system/`](workflow-system/) | awaiting approval |

### Done: don't reopen

- **Platform-core** (`platform-core/`, every F/R/OWNER row): all rows through R4 are merged
  and live (v0.235.0). Treat its briefs as history.
- Bell-dropdown cancel feedback and the Review page refresh after apply are both on `main`.
- 2026-12-18 quick fixes done directly: embedding requests carry their user tag again
  (`F7-09-EMBED-USER`), the stable-channel promotion no longer crashes on a pre-rewrite
  history entry, and the flaky `TestRetiredFetch_StaleListDropsRetiredBooks` is fixed.
