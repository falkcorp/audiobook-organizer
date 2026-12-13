<!-- file: docs/plans/platform-core/STATE.md -->
<!-- guid: 621bd548-9bb0-45e1-8e7b-31d3f7ef650e -->

# Platform-core planning operation — state

Evidence commit (HEAD of main at start): `748fd787a6d922c63dfb3bbb09da578a1418632e`.

| Item | Value |
|---|---|
| Spec branch | `docs/platform-core-spec-v2` (merged, deleted worktree); the 258-commit `docs/platform-core-spec` was closed unmerged as #4359 |
| Spec PR | #4360, rebase-merged into main (last spec commit on main `ac4368bdb`) |
| Spec revision branch | `docs/platform-core-spec-v3`: the D10–D14 revision and review rounds 13–15, cut from main as a separate PR |
| Plan branch | `docs/platform-core-plan`, on main after #4360 |
| Plan PR | #4376, rebase-merged into main |
| plan-op plugin | not installed; following the prompt's §5 manually |
| Advisor mechanism | no `advisor` tool exists; a single fresh reviewer at max effort (`reviews/spec-advisor-review.md`) |

## Phases

| # | Phase | Status |
|---|---|---|
| 1 | Raw data gathering | done (17 raw files incl. raw/00-baseline-build.md) |
| 2 | Design spec | done: 34 files under docs/specs/platform-core/ (~41k lines) |
| 3 | Spec review loop | done: 8 rounds of 7 antagonistic lenses, distinct BLOCKERs 20 → 10 → 9 → 6 → 5 → 2 → 1 → 0; every finding dispositioned (`reviews/spec-round-N-dispositions.md`) |
| 4 | Spec advisor review | done: READY WITH CHANGES; all findings accepted, simplifications adopted (A-1..A-17); then confirmation rounds 9–12 with BLOCKERs 3 → 2 → 1 → 0 |
| 5 | Spec confidentiality gate + PR + merge | done: gate PASS; #4359 (258 commits) was refused by GitHub (`This branch can't be rebased`), so the same tree was re-cut as 5 logical commits in #4360, re-gated (scrub 0, gitleaks 0) and rebase-merged |
| 5b | Spec revision for D10–D14 + review | done: every spec file revised (no backward compatibility, one cutover release R2 opened by the F2 foundation PRs); consistency pass; review round 13 (BLOCKER 2 / MAJOR 33 / MINOR 35), round 14 verification (1 / 13 / 19), round 15 re-check (0 / 4 / 7), every finding dispositioned and applied; 04 regenerated (v1.15.0, gates pass); see `reviews/spec-rounds-13-15.md`. Plan-gap fixes G1–G17 with review round 16 (0 / 3 / 7, applied); brief-sync gap fixes G18–G21 (05-rbac `CompileInput` and `Requirement.Kind()`, `core.outbox.*` audit actions, the log query's `limit`) and G22 (the library transfer-recovery schedule key); merged as #4368 |
| 6 | Implementation plan | done: `implementation-plan.md`, 134 tasks at merge (now 133 after D15, phase 10; 128 agent briefs under `docs/agent-tasks/platform-core/`, 6 owner checkpoints) in 46 waves; `task-summary.md`; `tools/inventory.json` and `tools/check_waves.py` (all six checks pass) |
| 7 | Plan review loop | done: rounds 1–3, BLOCKERs 4 → 1 → 0 (MAJOR 17 / 12 / 8), every finding applied; see `reviews/plan-rounds-1-3.md` |
| 8 | Plan advisor review | done: READY WITH CHANGES; accepted changes applied (review before T4 and flip merges, re-priced flips, the shell in R3, production-shaped rehearsal, freeze hotfix procedure, execution rules); two simplifications deferred to the owner |
| 9 | Plan confidentiality gate + PR + merge | done: gate PASS (scrub 0, gitleaks 0, manual review of the plan and 25 briefs); #4376 rebase-merged |
| 10 | Owner decisions D15 applied | done in this PR: spec 02 §2.6 and 14 §14.3.2; plan, inventory (133 tasks: R2-02 folded into OWNER-05, R1-31 now R1's executive summary), briefs, task summary and executive summary updated; all six checks pass |

## Artifacts

- `docs/plans/platform-core/raw/00-index.md` … `16-arr-domain-research.md`
- `docs/specs/platform-core/` README + 01–15 (34 files, ~41k lines); 03 is normative
- `docs/plans/platform-core/reviews/`: 12 review rounds, the advisor review, and a dispositions file for each; `spec-rounds-13-15.md` summarises rounds 13–15
- `docs/plans/platform-core/executive-summary.md`: plain-language summary of the revised design
- `changelog.d/2026-11-04_platform_core_spec.md`; supersede marker on `docs/architecture/2026-09-18-pluggable-media-platform-decision-record.md`
- `todo.d/2026-11-04_platform_core_followups.md` (out-of-scope defects, incl. the six live security hotfixes of 05-authn §11.1)

## Owner decision D10 (2026-11-04)

No backward compatibility: data formats, storage layouts, key names, HTTP paths, metric names, config keys and env names may change; dashboards and alert rules are updated to match. This supersedes the representation-neutral extraction (A-2) and every HEAD-parity, alias, compat-ledger and Gone-step mechanism. Working assumptions pending owner correction: user data is migrated forward one-way (never dropped); rollback = restore the pre-upgrade backup plus the old binary; third-party client APIs (the Audiobookshelf-compatible surface) keep their wire contract; the six security hotfixes stand; soak count and length are an owner choice. The brief-integration pass was stopped; an impact analysis is running, then the spec, plan and briefs are revised.

## Owner decision D11 (2026-11-04)

No soaks: at most an optional 1-day smoke run. Optimise for the shortest path to the finished extraction (a complete product fixed forward over a long staged project). Fewer, larger releases are fine. Safety kept: backup before migration, restore as rollback, the test suites.

## Owner decision D12 (2026-11-04)

F1: auto-update paused from the first R2 flip until R2 ships, so R2 is one cutover release. F2: API keys and ABS phone-app sessions survive the cutover; web sessions and one-time tokens reset; task and log history kept. F3: the only frozen external contract is the Audiobookshelf-compatible API (verified: unprefixed root routes mounted by `internal/server/wire_abs_routes.go`; the ABS handlers contain no webhook code); everything else may change. F4: the pre-migration checkpoint auto-deletes after 7 days. Releases: R0 hotfixes, R1 core runtime, R2 cutover, R3 cleanup. The spec is being revised by nine parallel revisers on disjoint files.

## Owner decision D13 (2026-11-04)

Q-H: the core module is `github.com/falkcorp/mediacore`. Q-B: the core repository is public. Q-A: licence Apache-2.0. A user (or its keys/identities) that cannot be converted at the R2 cutover stops the upgrade with a report naming the row, fixed or deleted by a CLI command (no quarantine-and-continue for identity). An account merge in progress refuses the R2 migration until it is finished; finished merges become permanent (no undo after R2). No old-URL redirects in the UI shell (`UIDescriptor.LegacyRedirects` and `legacyStorageKeys` removed).

## Owner decision D14 (2026-11-04)

ABO keeps PolyForm Noncommercial 1.0.0 (already its licence) and adds a commercial-licensing notice (`COMMERCIAL.md`, contact through the GitHub repository; no email in the repo). Code moving into mediacore is relicensed to Apache-2.0 at the split (sole copyright holder). Recorded in 12.

## Owner decision D15 (2026-11-05)

Q-I (a): a ruleset on `main` requiring the named checks, no bypass actors, GitHub's merge queue; `/parallel-sweep` never
admin-merges. R1 freeze kept. Q-G accepted as proposed. Q-C: the 15 v2 `Schedule` strings are deleted; the 14 defs a
scheduler `TaskDefinition` fires keep that cadence; `deluge.protected-paths-sync` stays manual. P14: Branch A. Advisor
S2 adopted (no flip-upgrade test; M8 registered once as `books.rewrite`, kept last). Advisor S3 + S5 adopted (the
freeze is the repository variable `RELEASE_FREEZE`, toggled by the owner in OWNER-02, OWNER-03, before F3-08 and in
OWNER-05; R2-02 removed). Recorded in spec 02 §2.6 and OWNER-01.

## Status (2026-12-13)

This section adds the F7-09 line to the 2026-12-05 status below. The rest of that section stands.

- **F7-09, the integrations flip, is merge-pending-rehearsal on PR #5319.** The code is complete across stages 1 to
  5. The PR is a draft and carries `hold-rehearsal`. It merges only after the full prod-copy rehearsal passes:
  baseline, flip, export, older and restore, with the brief's checks. It is to be rehearsed and deployed together
  with F8-04b.
- Owner rulings R1 to R32 are recorded in the PR (rulings table). Open items needing an owner ruling are filed in
  `todo.d`:
  - F7-09-PICKER: the server folder picker cannot list files or show exclusions over core's browse route.
  - F7-09-GB-ROWS: retire the Google Books limit rows after the flip.
  - F7-09-R29: transcription onto `Router.Transcribe`.
  - F7-09-EMBED-USER: the embeddings user tag.
- **Remaining plan tasks: 17**, unchanged until #5319 merges.

## Status (2026-12-05)

This section supersedes the F4-08 lines of the 2026-11-27 status below. The rest of that section stands.

- **F4-08, the sign-in flip, is live in production since 2026-12-02.** Checked read-only on the server on 2026-12-05.
  `make deploy-debug` installed a build of `05c4121ddee1` (`v0.232.1-rc.124-6-g05c4121dde`) at 09:59 EST. Its first
  boot logged "kernel: cutover preflight passed", applied `books.level-2` and then ran M3 (`books.identity-cutover`)
  from 09:59:58 to 10:00:01 EST. `05c4121ddee1` is 8 commits after the rehearsed SHA below and changes 0 build-input
  paths. Every boot since has skipped both cutover steps as done, and core's `/api/core/v1` sign-in routes answer.
  As of 2026-12-05 production runs `v0.232.1-rc.132` (`9f084a9d152a`, installed 2026-12-03), still on core identity.
  - The first prod-copy rehearsal failed at cell 6: a real per-user merge measured 127.65 MB, over the provisional
    64 MiB identity merge batch cap. The owner raised the cap to 256 MiB (#5066). The rest of the fix-forward landed as
    one integration PR, #5067, merged 2026-11-28.
  - Rehearsal 3 ran on the deploy SHA `6185c78faa6c3c7db0c051b1825388ac38a273c1`, the merge of #5144. Its verdict was
    READY at 2026-12-02 07:25 EST, after the restore-twice re-run (3c). Every line passed or was accepted by name by
    the owner: `boot_refuses_78` (Pebble housekeeping plus the refused boot's own log lines), the M3 "verified" log
    line (printed only by #5070), cut-states R7 on a read-only snapshot, and the no-network asin-backfill failure
    after a rollback-restore.
  - The Step 0 helper install script (#5147) merged 2026-12-02. Books level 2 (M3) is pinned in `ShippedLevels` by
    #5154.
  - Pre-release `v0.232.1-rc.93` (cut from the unfixed #5061 commit) stays marked "do not install".
- **Flips live in production: 2 of 8** (F3-07 since 2026-11-22, F4-08 since 2026-12-02).
- **Remaining plan tasks: 17.** F5-18, F6-03, F7-09, F8-04a, F8-04b, R2-01, OWNER-05, F9-02, F9-03, F9-04, F9-05, R3-01,
  R3-02, R3-03, R3-04, R3-05, OWNER-06.
- **Order from here:** F5-18; then F6-03 with F8-04a, and F7-09 with F8-04b, each pair rehearsed together and deployed
  once; R2-01 and OWNER-05; then R3 and the web shell.
- **Rollback after the identity flip** is `make rollback-restore`, never a plain `make rollback`: the pre-flip binary
  refuses the flipped store with exit 78 (rehearsal 3, pass 3 `older`).

## Status (2026-11-27)

This section supersedes the "ON HOLD" line of the 2026-11-16 direction below: the owner lifted the flip hold on
2026-11-19, and flips merge and deploy once they are at 0 blocker and 0 major with a passing prod-copy rehearsal.

- **Merged: 117 of 135 plan tasks.** 18 remain: F4-08 (merged, not deployed), F5-18, F6-03, F7-09, F8-04a, F8-04b,
  R2-01, OWNER-05, F9-02, F9-03, F9-04, F9-05, R3-01, R3-02, R3-03, R3-04, R3-05, OWNER-06.
- **Flips live in production: 1 of 8** (F3-07, settings and secrets, since 2026-11-22).
- **F4-08, the sign-in flip, is on main as #5061 but must not be deployed yet.** It was merged with 19 failing checks
  and before a passing rehearsal. The prod-copy rehearsal of that commit fails, so it is not deployed. The fixes are
  collected on one branch that must be green by itself and rehearsed at its exact commit before any deploy.
  Pre-release `v0.232.1-rc.93` was cut from the unfixed commit and is marked "do not install".
- **Order from here:** F4-08 fixes and deploy; F5-18; then F6-03 with F8-04a, and F7-09 with F8-04b, each pair
  rehearsed together and deployed once; R2-01 and OWNER-05; then R3 and the web shell. R3 and F9 work is prepared on
  branches now and merges after OWNER-05.
- **Dates:** the 2026-11-30 target is not reachable for the whole plan. Projection: R2 on 2026-12-02 or 12-03, R3 on
  2026-12-04 or 12-05.
- **Guard:** an unrehearsed flip PR carries the `hold-rehearsal` label. A required check for it is filed as
  FLIP-HOLD-CHECK.

## Direction (2026-11-16)

The owner's answers of 2026-11-16 change how the rest of the plan is worked. They are recorded in plan §(n) item 13
(direction, agent cap, review tiers) and §(l) item 7 (F9 in R3).

- **Product work comes first.** All seven flip rows (F3-07, F4-08, F5-18, F6-03, F7-09, F8-04a, F8-04b, F9-03) are ON HOLD until
  the owner lifts the hold. No agent starts, enqueues or merges one. The superseded line "finish the refactor as fast as
  possible" (Owner 2026-11-07, under Blockers) still stands for the "no owner gates, no burn-in" part only.
- **At most 3 agents** work on dark platform rows at a time.
- **Two review tiers.** A purely dark row (code no live path executes) merges at 0 blocker and 0 major with CI green; no
  mutation pass. Its minors go on a per-subsystem "must be empty before the flip" list: headerless `todo.d/` fragments
  named `todo.d/<date>-<subsystem>-must-be-empty-before-<flip row>-flip.md` (first example: `todo.d/2026-11-16-jobwrites-must-be-empty-before-f5-18-flip.md`, merged in #4683 `d98ee6a67` and still in `todo.d/` on main, not yet folded into `TODO.md`), each entry
  opened by a bold id that ends in the flip row (`**JOBWRITES-F5-18**`). Fragments fold into `TODO.md` daily and
  are deleted, so the list is every entry whose id ends in that flip row, in `todo.d/` and in `TODO.md`. The flip row
  will not merge while one is open. Flips, security rows and any code a live
  path executes keep the full bar: adversarial review, mutation pass, delta rounds.
- **F9, the whole web shell, moves to R3.** F9-01 to F9-05 all merge after OWNER-05. F9-01 moved from W31 to W41,
  F9-05 from W41 to W42, F9-02 and F9-04 from W42 to W43; F9-03 stays W44. No R2 row depends on an F9 row (checked
  against every `depends_on` in `tools/inventory.json`); OWNER-05's prose that said it follows F9-03 was stale and is
  corrected. Critical path 82 to 83.5 working days (F9-01 is now on it); 106.5 in lockstep is unchanged. The plan
  sentence that allows the move is §(l) item 7 ("09 lets the shell slip to R3"), with §(b)'s F9 row ("it moves to R3
  unchanged") and R2-01's inventory note ("If F9 slips to R3, this PR drops F9-03 from its dependencies").
- **F5-18 is to be split** into dark prep rows that land before the flip. The proposal, with every obligation and its
  source, is `docs/plans/platform-core/F5-18-prep-split-proposal.md`; it creates no brief and changes none.

Counts (computed 2026-11-17 from the Execution table below against the 134 ids of `tools/inventory.json`; F8-04 was split into
F8-04a and F8-04b on 2026-11-20, which makes it 135 ids and 129 agent rows, so read the figures below as 98 of 129 merged, 31 remaining): **98 of 128
agent briefs merged, 30 remaining**; owner checkpoints recorded in the table **4 of 6** (OWNER-01, OWNER-02, OWNER-03, OWNER-04;
OWNER-05 and OWNER-06 are not reached); **102 of 134 rows recorded, 32 remaining**. Not
counted as briefs: F4-02b and the R1-25 follow-up (table rows without an inventory id) and the side PRs. The 30 agent
rows remaining: F3-07, F3-08, F4-08, F5-03, F5-04, F5-05, F5-12, F5-13, F5-14, F5-16, F5-18, F5-19, F6-03, F6-04,
F6-05, F7-08, F7-09, F8-02, F8-04a, F8-04b, F9-01, F9-02, F9-03, F9-04, F9-05,
R2-01, R3-01, R3-02, R3-03, R3-04, R3-05.

## Execution

| Wave | Rows | Merged (PR, commit) | Notes |
|---|---|---|---|
| W01 | R0-01 | #4385 `98e06bfd2` | toolchain go1.27.3; drift 57 → 58 (a file-header `1.27.2`, not a pin) |
| W01 | R0-02 | #4388 `3169acbd6` | step-8 STOP: 3 tests asserted the defect; lead approved, 5 paths added to the inventory; bootstrap skill documents the 403 |
| W01 | R0-04 | #4387 `d27b893b2` | no drift |
| W01 | R0-06 | #4389 `32c432b12` | CodeQL `go/request-forgery` fixed with a release-tag match at the URL site; the AppConfig read ratchet kept by `config.Snapshot()` |
| W01 | OWNER-01 | — | owner answers recorded 2026-11-05 on #4382 (https://github.com/falkcorp/audiobook-organizer/issues/4382#issuecomment-6668510906): P14 Branch A, Q-I (a) with the merge queue, R1 freeze kept, Q-G accepted; the brief's Status line says the same. Added to the table 2026-11-17: W01 predates the table's first entries for owner rows, so it was never listed |
| W02 | R0-05 | #4391 `d617240ac` | T4 independent review: 0 BLOCKER, 1 MAJOR (blank saved password trimmed, invisible to P14) reverted to the brief, pinned by two rows; first PR through the merge queue |
| W02 | R0-03 | #4393 `1df727a55` | step-6 STOP: 2 master-list tests asserted the defect; lead approved, 1 path added to the inventory |
| W03 | OWNER-02 | — | owner-authorized run 2026-11-06: R0 production release **v0.223.0**, deployed, `RELEASE_FREEZE=R1`; recorded on #4382 |
| W04 | R1-35 | #4394 `7b2560718` | merge queue dropped it twice (concurrency cancel of the queue run), fixed by #4403; step-5 release checks clean |
| W05 | R1-01 | #4397 `88a962140` | owner overrode the 09 §9.2.10 move window ("no waiting"); Dockerfile `core/` COPY left to R1-04 per inventory |
| W06 | R1-02 | #4407 `ef186c16c` | e2e `merge_group` runs never cancelled and chromium-only (same check name as the PR run); ruleset +3 checks after merge |
| W06 | R1-11 | #4405 `2f774e3d8` | 8 writes through `Mutate`; `TestNoDirectAppConfigWrites` AST guard |
| W06 | R1-22 | #4406 `2fdf0b475` | pure move, 8185 decls byte-identical except NewPebbleStore/RunMigrations: 12 slog calls moved to `internal/logger` (owner decision; ratchet at its file ceiling) |
| W07 | R1-12 | #4411 `41042309b` | merged with Woodpecker staticcheck red (SA1029); follow-up #4413 also lets `MethodSessionDelegated` change credentials (owner decision, spec amendment in seams.d) |
| W07 | R1-07 | #4410 `f1f9936ca` | move window: internal/lifecycle and internal/logging into core (core/lifecycle, core/log); R1-12 follow-up #4413 `a206c56f8` merged alongside |
| W08 | R1-10 | #4430 `58456d7de` | move window; T3 with an independent Opus review: 0 BLOCKER, 0 MAJOR, 8 MINOR (served /metrics identical apart from the instance id); 3 MINORs fixed on the branch, 4 filed as todo.d; `.errcheck-baseline` 770 → 726 (earned by earlier PRs, R1-10 net zero); deployed 2026-11-07 10:10 |
| W09 | R1-03 | #4417 `73dd3dbb7` | per-module `make ci`: core ratchets, the core/4 shard, core in nightly, CodeQL and Woodpecker; core's errcheck exempts `errors.AsType` (matched at root by #4434) |
| W09 | R1-32 | #4436 `fbda477b0` | T3: independent review, verification review and re-verification, last verdict 0 BLOCKER / 0 MAJOR; 3 MINORs go to a follow-up PR before R1-36 touches core/log; deployed 2026-11-07 |
| W10 | R1-04 | #4438 `9f4534d5b` | docker-image PR job and the embed-context check; the first real image build ran in CI |
| W10 | R1-09 | #4437 `3caa19fff` | move window: core leaves (version 0.1.0, entity, coretest's injected logger) and the flight recorder into core/health |
| W11 | R1-05 | #4442 `a2489b830` | one web build entry point (`scripts/ci/build_web.sh`, `make web-deps` stamp); Dependabot `/core/web` entry deferred to R1-30 |
| W11 | R1-08 | #4444 `6e4bab4da` | move window: library leaves into core/library; split into a pure-move commit and a rewrite commit to pass the 90% rename-similarity move gate; deployed 2026-11-07 16:31 |
| W11 | R1-29 | #4443 `916303c18` | react-router-dom 7 to react-router 8.5.1 across 144 files; deployed 2026-11-07 16:31 |
| W11 | R1-36 | #4445 `1f3e980dd` | T3: independent review, re-verification and delta review, last verdict 0 BLOCKER / 0 MAJOR; CodeQL fixed in code (ABO-side `SanitizeLogValue` barrier kept at flagged sites; flight recorder quotes outside values with `%q`, a recorded deviation from brief step 7); deployed 2026-11-07 16:55 |
| W12 | R1-13 | #4450 `80077b7ea` | T4: independent review NOT MERGEABLE (1 BLOCKER: disabled modules' `/api/<id>/` and core's `/api/core/` never claimed; 3 MAJOR: shutdown budget overrun, native subtree routes, Go type names in 400 details; 10 MINOR), all fixed with tests; verification review mergeable plus a Router registration race fixed before merge; coined `Deps.RequestRestart` (owner asleep, recommended option); deadcode ratchet now runs per module and counts core's exported SDK surface as live |
| W13 | R1-14 | #4452 `31af8a05c` | T3: independent review found 1 BLOCKER (the "/" fallback ran gin handlers the mux never admitted, e.g. `GET /files/..`), fixed with a root handler admitting only GET/HEAD "/"; staticcheck S1021 fixed; dropped from the merge queue once by a Repo Guards timeout (slow runner disk cleanup, fixed by #4454 `6abf6e9dd`); deployed 2026-11-07 22:40 |
| W14 | R1-37 | #4458 `30906a80b` | T3: coretest in-process harness, client and `RoutesHavePermissions`. The check-commits-build move gate failed on a 73 %-similarity logcapture move, fixed by splitting a pure-move commit (`7642abc8f`) from the rewrite. The gate's per-commit fresh worktree had pushed a 33-commit PR past its timeout, fixed by #4461 `216401f74` (one reused worktree); deployed 2026-11-08 |
| W15 | R1-20 | #4453 `77f89c4f6` | T4: core storage engine, dark. The first independent review found 4 BLOCKERs and the verification review found more, all fixed. The final round made a preset filesystem win over `OpenOptions.FS` and renamed the identity key `dir_dev` to `dir_fsid`. 48 commits. The unsharded check-commits-build hit its 30-minute cap, so #4463 `7a88eb352` split it into 4 shards. The same PR made dashboard-reference survive a GitHub release CDN outage (504s): cached tarball, retry, then a module-proxy build of promtool. Deployed 2026-11-08 |
| W16 | R1-15 | #4467 `f464fabdc` | T4: composition root. Two review rounds; the verification round passed all 16 first-round items with 10 of 10 mutation probes caught. The HNSW snapshot export moved off the stop path, with a reconcile-on-boot replacing the keys sidecar and a 10 % tombstone ceiling. Re-cut as a new PR (#4455 closed) after the rebase onto R1-20. A shard runner crash on non-UTF-8 test output was fixed by #4464 `2cea11c6c`. One pre-existing gap (a crash that leaves the embedding row count unchanged is never reconciled) goes to a follow-up with a clean-stop marker. Deployed 2026-11-08 |
| W17 | R1-16 | #4470 `4881ead74` | T3: sdnotify moved into core; READY, STOPPING and EXTEND_TIMEOUT_USEC (only while starting) from the kernel. Reviewed MERGEABLE; re-cut onto main after R1-15 (r3). Deployed 2026-11-08: the Type=notify unit reached active on READY |
| W18 | R1-33 | #4474 `0ac2cf1dc` | T1: stop settings. Compose stop_grace_period 60s and launchd ExitTimeOut 60 against a 25 s core budget plus 10 s store drain; `ABO_CORE_SHUTDOWN_BUDGET` read at serve start (invalid value refuses to start, naming the variable). Re-cut twice (#4456, #4471) for the R1-15 wire and an R1-16 conflict. Deployed 2026-11-08 |
| W19 | R1-34 | #4477 `c78a9f681` | T3: explicit ServiceDefs lists replace init() registration. Independent review proved production parity (identical def and resolution-order dumps, base vs head); follow-ups pinned the resolution order, made the link test require every ServiceDefs package in the list, removed the vestigial Container.Include and bannered two stale architecture docs. Re-cut for R1-15 and R1-16 (#4472 closed). Deployed 2026-11-08 |
| W20 | R1-21 | #4480 `6dc509670` | T4: journaled restore swap (P0a) in core. Reviewed MERGEABLE; test-gap commits pin the Lstat, directory check and mode-first order, refuse device queries on an unknown filesystem and fail closed on a filesystem neither real nor in-memory. Re-cut onto main after the R1-15 conflict (#4466 closed). Not wired into the books boot yet. Deployed 2026-11-08 |
| W21 | R1-18 | #4485 `7d7a3474c` | T3: logging stages into core (redaction, file output, metrics bridge). Deviations: `subsystem` is a log attribute, not a message prefix (grep `subsystem=db-optimize`); context attributes follow the record's own; `kernel.Config.LogDir` is separate from R1-21's StateDir. Two CI rounds folded into the introducing commits (op-context attrs on the stdout default, one `database.Store` reference, metrics contract with a new `sink` key); #4481 and #4484 closed. Deployed 2026-11-08 |
| W22 | R1-17 | #4487 `9be9adc96` | T4: perimeter into core stages (peer, request ID, telemetry, recovery, access log, headers, CORS, cross-origin, compression) plus gin leaves. Two review rounds and a delta review (MERGEABLE, 0 blockers); deviation 16 gin half fixed (Basic gate 401 keeps `Vary: Origin` under gzip); deviation 15 accepted until F3. Reconciled with R1-18's Activity tap (access lines stay off the feed). Re-cut so every commit is green (#4478 closed). Deployed 2026-11-08 |
| W23 | R1-19 | #4488 `af4432e3c` | T2: build identity: `--version-json`, `--print-upgrade-floor`, `app.BinaryID`, UI build-ID meta and the stale-build banner; the docker-image job's `PROBE_BUILD_ID` probe is on and passed on the real image. Re-cut for R1-17 (#4482 closed). Deployed 2026-11-08; `--version-json` verified on the deployed binary |
| W24 | R1-30 | #4495 `f6f57bc7f` | T2: `core/web` npm workspace with `@mediacore/api-client` 0.1.0, consumed by `web/` through `file:`; both Docker frontend stages build it. Three CI rounds: CI's frontend job now builds the package first (`scripts/ci/ensure_core_web.sh`), minimatch overridden to 11.x under eslint only (GHSA-g3hv-75wg-m249), four permissive dev-dependency licences named in `allow-dependencies-licenses`, ruff format (#4483, #4491, #4494 closed). Deployed 2026-11-08 |
| W25 | R1-06 | #4498 `de0ab0a1d` | T2: report-only core version check in core's merge gate, `core-checkpoint` job in the production release, `make -C core readiness` with the SC scripts, and a nightly split-readiness fold-in through the CI bot app (not a PAT). Draft #4489 closed after the re-cut |
| W26 | R1-23 | #4504 `552d57c4f` | T4: storage flip: the kernel opens the one store at P2 and takes the pre-migration checkpoint before the first write; books reaches its rows only through strict claims (`ABO_CORE_STORAGE_CLAIMS_MODE=shadow` is the emergency dial; scans stay clipped either way). The review's six unregistered key families are covered by a registry-independent claim-violation guard. Re-cut three times (#4493, #4501 closed). Merged 2026-11-09; deployed with R1-24 (see W27) |
| W27 | R1-24 | #4507 `c8421370a` | T3: checkpoint sweeper, `prune-checkpoints` and authenticated storage tokens; deletes the plaintext-secrets copy the first R1 boot leaves, which ends the deploy hold after R1-23. Creates `core/app/offline.go` and `cmd/offline.go` ahead of R1-25's `OfflineCommands`. Re-cut onto main after R1-23 (#4500, #4502 and #4505 closed). Merged 2026-11-09. R1-23 and R1-24 deployed together 2026-11-09 03:13 EST at `c8421370a`: service active, NRestarts=0, pre-migration checkpoint taken, books#67 and books#68 applied, no errors |
| W28 | R1-25 | #4522 `9c1bc411b` | T4: offline restore and reset. Merged 2026-11-09 15:17 EST, deployed 15:20, healthy. Supersedes #4510, #4516 and #4518 |
| W28 | R1-25 follow-up | #4526 `46e2fee46` | SF-1 and N-1 to N-4 from the review. Merged 2026-11-09 16:14 EST; supersedes #4525; deployed with #4528 at 18:37. Not a plan row |
| W29 | R1-26 | #4528 `7912f4a52` | rename `internal/database` to `internal/books/store` (import paths first, then the type-name strings and repo-relative paths). Merged 2026-11-09 18:35 EST, deployed, healthy |
| W30 | R1-27 | #4531 `fde1867cd` | deploy and rollback tooling. Supersedes #4523, #4527 and #4530 (and the draft #4519). Merged 2026-11-09 19:20 EST, deployed, healthy. Owner action done: `host.conf` installed 2026-11-21, the root-owned rollback helpers 2026-11-21, P6's reinstall 2026-12-02 (verified on the host 2026-12-05) |
| W31 | R1-28 | #4532 `b571caa6a` | `unit-lifecycle` CI job (fake-migration and staged-restore cells, swap.lock state-directory rules). Supersedes #4524 (and the draft #4520). Merged 2026-11-09 19:57 EST, deployed, healthy |
| W32 | R1-31 | #4533 | R1's executive summary (docs only). Supersedes #4529. Merged 2026-11-09 |
| W33 | OWNER-03 | — | owner-ordered run 2026-11-10: P12 Branch A; R1 production release **v0.224.0** (run 42777399688, `release-type=minor`, tag `d977adb1c`), R1 release-note lines prepended; deployed `v0.224.0-1-ga9d9f2136`, `/health` ready; smoke run skipped; kept; `RELEASE_FREEZE` deleted; recorded on #4382 |
| W34 | F4-10 | #4537 `41743d7f1` | T2: `CoreFixedGroup` and the two exact core patterns; a fixed-group route is exempt from the shadow graph; a legacy route over an entry is refused only once a fixed route serves it (dark reading). Merged 2026-11-10 |
| W34 | F2-10 | #4536 `3d5b6327c` | T2: `core/health` readiness registry, kernel storage and secrets components, the `HealthPostureTokens` bridge. Staged code baselined in the deadcode ratchet until a row adds the App health accessor (open seam). Merged 2026-11-10 |
| W34 | F4-04 | #4541 `670e09b80` | T3: events bus and catalog, backup revocation journal (dark). Security review: no payload in drop or panic logs; journal refuses a file behind `journal_head`, flock, broken `File` keeps `Gap`. T3 review 0 BLOCKER; both MAJORs and three MINORs fixed in-PR. Merged 2026-11-10 |
| W34 | F2-07 | #4540 `570693717` | T2: `core/audit` store, 64-action table, async writer. Security review: open denial folds capped; fold key gains target and reason (owner's take-recommended directive), 05-rbac §7.3 amended. Merged 2026-11-10 |
| W34 | F2-08 | #4543 `2101b9845` | T2: fixed `core:*` scope catalog declared by the kernel (dark). Re-cut of #4538 (merge-queue `merge_conflict` on the deadcode baseline). Merged 2026-11-10 |
| W34 | F2-09 | #4544 `f797a0217` | T2: every core config section declared, 208 keys in 32 sections (dark). Re-cut of #4539. Open seams for F3-01, F3-02, F3-06 in `seams.d/F2-09.md`. Merged 2026-11-10, deployed with the wave, healthy |
| W34 | F2-12 | #4542 `954f7a35a` | T3: R2 corpus stage 1 written by R0 v0.223.0 on a GitHub-hosted linux/amd64 runner (temporary workflow, removed), 1.8 MB. T3 review: four MAJORs fixed and regenerated; re-verify 0 BLOCKER. A follow-up PR fixes the remaining answer normalization before F2-15. Merged 2026-11-10 |
| W35 | F2-01 | #4547 `330d40d58` | T2: tasks public API and the `taskstest` kit (dark). Follow-ups #4551 `3cd26c7dc` and #4554 `bc8ce00ab`. Merged 2026-11-10 |
| W35 | F2-13 | #4549 `83b77f605` | T3: R2 corpus stage 2, the overlay and blockers (dark, test data only). Follow-up #4555 `5c3cf2ba1`. Merged 2026-11-10 |
| W35 | F4-01 | #4548 `702da1347` | T3: core RBAC store, service and seeds (dark). Merged 2026-11-10 |
| W35 | F3-01 | #4563 `b6d4e986b` | T3: core config loader, override store and importer (dark), inside the announced move window over `internal/config/`, `internal/arch/layering_test.go` and `scripts/ci/short_test_weights.json`. Re-cut of #4550, #4557, #4559 and #4560 after rebase conflicts and a coverage-floor fix. Review follow-up #4564 `a371841d1`. Merged 2026-11-10, deployed, healthy; the move window is closed |
| W36 | F3-05 | #4567 `c3b07800d` | Stage 8 Basic gate with HEAD's exempt set and the no-password refusal (dark). Follow-up #4570 `a754970da` (Build-recorded facts, slash fail-open, posture race). Merged 2026-11-10 |
| W36 | F4-09 | #4568 `a98ac813b` | `core/internal/authz`: compiled checker, `AuthDisabled` and `ForSystem(cat, perms)`, and `NoSystemPrincipalOutsideKernel` (dark). Merged 2026-11-10 |
| W36 | F2-02 | #4572 `32db27b29` | Tasks native stores, importer and `StoresSuite` (dark). Re-cut of #4569. Merged 2026-11-10 |
| W36 | F2-14 | #4573 `a309aa2bb` | Production-shaped store and boot-time measurement. Unblocked by OWNER-04. Merged 2026-11-10 |
| W36 | F3-03 | #4571 `47d1ce946` | Core secrets: keyring, sealed records, importer and the offline keyring commands (dark). Follow-up #4576 `cfc281eb3` (wrapped-store formatting leak, key-digest race, dangling keyring path). Merged 2026-11-10 |
| W36 | F2-06 | #4575 `4177a932f` | `datamigrate` and the BootBlocking runner (dark), with the storage DataStep seam (see the open owner item under Blockers). Re-cut of #4574. Merged 2026-11-10, W26 deployed with the wave |
| W36 | OWNER-04 | — | owner answered the read-only production counts: https://github.com/falkcorp/audiobook-organizer/issues/4382#issuecomment-6781137669. |
| W37 | F2-03 | #4591 `8e8f8e39d` | T4: fresh task executor and parity kit in `core/internal/executor` (dark: ABO builds no executor before F5). Linear re-cut of #4586. Follow-ups #4594 `8325bcac6` (overtaken cancel, Enqueue permission, fail-closed apply, Decide identity) and #4597 `702fcfd0d` (priority bound, Dedupe folds into running runs, system-actor intersection test). Merged 2026-11-11 |
| W37 | F4-02 | #4596 `aa78aca73` | T4: F4-02a, core identity store, auth service, stage-12 middleware, password sign-in and user methods (dark). Re-cut r3 of #4590 and #4593 (move similarity and a CodeQL finding); built from the approved commits plus one fix. Merged 2026-11-11 |
| W37 | F4-02b | #4599 `bb527655d` | T4: invites, temp-login and reset links, sign out everywhere, user merge, bootstrap redeem and setup, the `Compat` handle and auth-off mode in `core/auth` (dark). Follow-up #4604 `fefebc9d7` (plain-link target guard, mint and bootstrap edges). Merged 2026-11-11 |
| W37 | F2-15 | #4580 `1e7517711` | T3: R2 cutover-suite harness and restore drill, with the `r2-cutover-suite` gate job. Follow-up #4582 `2a95a804b` (the overlay becomes its own module so root `go mod tidy` skips it). Merged 2026-11-11 |
| W37 | F2-17 | #4578 `cb121c96c` | T3: `oplint` moves into core as `core/archtest/tasklint` over core's task model, with two new archtest guards; books runs it against a shrink-only exemption union (dark, tests only). Follow-up #4584 `4df68b661` (constructor allowlist, discarded kinds, named registration roots). Merged 2026-11-11 |
| W37 | F3-02 | #4588 `84daa0cf8` | T3: core config env and file grammar, fail-closed keys, retired names and the config check command (dark; ABO passes none of the options until F3-07). Linear re-cut of #4581 after the merge queue dequeued it as a merge conflict. Merged 2026-11-11 |
| W37 | F7-01 | #4592 `ab2a561cc` | T4: core integrations instance registry and native store (dark). Three review rounds of mutation testing on the origin-trust and secret-binding rules. Merged 2026-11-11 |
| W37 | F3-04 | #4598 `438ca52c9` | T4: storage cutover machinery in `core/storage`: level step, sealed quarantine, cutover preflight, `KindRewrite` and the dry run (dark; nothing runs at boot until F2-16 wires `DataMigrations` and F3-07 registers the steps). Linear cherry-pick re-cut of #4583. Merged 2026-11-11 |
| W37 | F2-04 | #4601 `b4198951c` | T3: fresh core scheduler (`core/internal/scheduler`) and the schedule-parity harness (dark). Re-cut r3 of #4595 and #4600, both dequeued on the deadcode baseline after other rows merged. Merged 2026-11-11 |
| W37 | F7-04 | #4602 `5b47e17bd` | T2: core download contract and the Deluge adapter `core.deluge`, phase 1 only (dark; nothing registers it until F7-09). Merged 2026-11-11 |
| W37 | F2-11 | #4603 `8f5075e04` | T2: minimal owner registrations of the three late-owner task kinds (integration release-holds, AI batch-poll and diagnostics export), each over a one-method interim backend (dark). Merged 2026-11-11 |
| W37 | F2-05 | #4608 `bf84bfc1d` | T2: native task routes in `core/internal/taskhttp`, the `hello.count` task and the executor window-start guard (dark; nothing mounts the routes). Merged 2026-11-11 |
| W37 | F4-03 | #4609 `3ed4c1ee5` | T3: OIDC moves into `core/auth/oidc` with the native-app hand-off, and Cloudflare Access consolidates into `internal/cfaccess` as an owner-proof auth extension (dark; ABO's sign-in is unchanged). Merged 2026-11-11 |
| W37 | F7-10 | #4606 `4bafbf760` | T3: dark integrations instance, test, health and hold routes in `core/internal/integrationhttp`; nothing mounts them until F7-09. Follow-up #4607 `57fec82b9` (a refusal never quotes the submitted URL). Merged 2026-11-11 |
| W38 | F4-05 | #4616 `c382e9730` | T3: native identity, role, audit, settings, reset, module and UI routes in core (dark). Merged 2026-11-12 |
| W38 | F7-02 | #4619 `035227050` | T3: `core/providerhttp` outbound gate, egress guard and metadata contract (dark). Re-cut r3 of #4610 and #4615. Merged 2026-11-12 |
| W38 | F2-16 | #4617 `aebd1429a` | T3: the kernel wires the F2 foundation (tasks, scheduler, config, audit, events, health) into the boot. Follow-up #4629 `024ba0c4a` builds the core config store only when tasks need it (the `examples/hello` race matrix went from 534 s back toward main's 161 s). Merged 2026-11-12 |
| W38 | F3-06 | #4611 `59ca0d860` | T4: books cutover: generated rename table, frozen HEAD codec and cipher, M2, and books' M7 importers (dark). Follow-up #4628 `393236387` (blob-absent viper keys seeded, host `concurrent_scans` default). Merged 2026-11-12 |
| W38 | F7-07 | #4621 `d14f6fd75` | T3: full-text index contract, derived generations and `bleveindex` (dark). Follow-ups #4625 `67722caaa` (bounded backoff eviction, token-keyed retries) and #4643 `ad4a1925a` (an all-refused chunk backs off per document). Merged 2026-11-12 |
| W38 | F4-11 | #4622 `40278429f` | T4: authenticated revocation journal and the boot re-apply in `core/backup` (dark). Follow-up #4645 `c99de8d84` (durable unapplied queue for unknown journal kinds). Re-cut r2 of #4605. Merged 2026-11-12 |
| W38 | F5-01 | #4627 `0217c2e1f` | T3: maintenance jobs become task kinds. Follow-up #4641 `20693a61b` (write-verb oracle, resume wording, test renames). Merged 2026-11-12 |
| W38 | F6-02 | #4632 `eda3f655f` | T3: `core/realtime` hub, SSE and `eventhttp` (dark). Re-cut r2. Merged 2026-11-12 |
| W38 | F5-02 | #4634 `e1acc58ee` | T3: repairs fixers become fixer kinds. Follow-up #4647 `b01a5d930` (fixer-stores guard, refused run state cached). Merged 2026-11-12 |
| W38 | F7-06 | #4635 `21d5355f1` | T4: core library completed, built dark. Re-cut r2. Merged 2026-11-12 |
| W38 | F4-06 | #4640 `c9791034f` | T4: books cutover identity step M3 with the read-only preflight and cutover blockers (dark). Merged 2026-11-12 |
| W38 | F6-01 | #4648 `257f3f1b0` | T4: `core/outbox`: same-batch staging, commit-ordered intake, the relay task and consumers (dark). Re-cut r3. Merged 2026-11-12 |
| W38 | F8-01 | #4653 `bfb2d4fc6` | T4: core backup and restore (dark). Re-cut r3. Merged 2026-11-12 and deployed 15:28 EST |
| W38 | F7-03 | #4655 `6bb29e45b` | T4: core AI router, the `core.openai_compat` adapter and durable batch jobs (dark). Re-cut r2. Merged 2026-11-12 22:22 EST; not deployed yet |
| W39 | F7-05 | #4662 `042c67282` | core notify service with webhook and email channels (dark). Merged 2026-11-13 |
| W39 | F5-15 | #4659 `5112ee600` | native system-log journal in `core/log`, importer, tap and books cutover step M5 (dark; nothing registers the step or starts the tap until F5-18). Merged 2026-11-13 |
| W40 | F4-07 | #4668 `68d6bc3c0` | T3: the reach oracle's books half with R0's recorded baseline (dark; tests and recorded data). Merged 2026-11-15 19:34 EST |
| W40 | F8-03 | #4658 `34d4751ca` | T3: core health completed: probes, diagnostics and sysinfo (dark), after twelve review rounds. Its follow-up row F8-03b (the share-safe diagnostics bundle, brief `F8-03b-share-safe-bundle.md`) is the next row, merged as #4679. Merged 2026-11-15 19:44 EST |
| W40 | F8-03b | #4679 `72f9414cd` | T3: the share-safe diagnostics bundle by structural redaction (dark; keeps wipe-to-end-of-line). Merged 2026-11-17 01:42 EST |
| W40 | F5-06 | #4678 `1c402d70e` (row commit `40c594c29`) | T2: native kinds group 1 and six Effects resources (dark). One of six rows rebase-merged in the one integration PR #4678; supersedes the closed #4669. Merged 2026-11-16 01:18 EST |
| W40 | F5-07 | #4678 `1c402d70e` (row commit `0eb8fa998`) | T2: native kinds group 2 (dark). Supersedes the closed #4663 |
| W40 | F5-08 | #4678 `1c402d70e` (row commit `0f5eaef88`) | T2: native kinds group 3 (dark). Supersedes the closed #4660 |
| W40 | F5-09 | #4678 `1c402d70e` (row commit `d44dee0ed`) | T2: native kinds group 4: whisper intros, duration backfill, ident index (dark). Supersedes the closed #4667. The yield-margin boundary mutant is recorded as equivalent in practice (`1c402d70e`) |
| W40 | F5-10 | #4678 `1c402d70e` (row commit `dee75f759`) | T2: native kinds group 5 (dark). Supersedes the closed #4665 |
| W40 | F5-11 | #4678 `1c402d70e` (row commit `d2b2dec03`) | T2: native kinds group 6, optimize child wait, opchange index (dark). Supersedes the closed #4664 |

Side PR 2026-11-15 (not a plan row): #4677 `efb6c6e9d` (test-only: the executor's await tests count their goroutines from a bubble stack dump, not `NumGoroutine`), merged 2026-11-15 23:08 EST. Follow-up PR #4683 `d98ee6a67` (the live job write table derived from the traced store table, F5-01's table), merged 2026-11-17 01:45 EST. Side PR #4682 `b3cb300f6` (applygate: stop refusing correct matches over track ordinals and collected editions; product work, not a plan row), merged 2026-11-17 02:23 EST.

Side PRs this period (not plan rows): #4400 `0f5f0d509` (promote dispatch with `GITHUB_TOKEN`), #4401 `cd7578a2c`
(github-common pins → `23ed8a4`, nightly e2e skipped: it starts no server), #4402 `18348c535` (v0.223.0 changelog
collected by hand), #4403 `5c6d4d598` (merge-queue runs never cancelled); github-common #386–#388 (Rust toolchain
input, minimatch override, changelog collection lands through a PR when direct push is refused).

Side PRs 2026-11-10 (not plan rows): #4553 `77d62638b` (server `afterListen` and stop data-race fix) with follow-ups #4558 `2edd4879e`, #4561 `c21dffe73` and #4562 `f4ae268ee`; #4565 (Dockerfile `go mod download` retry) is in the merge queue.

Side PRs 2026-11-11 (not plan rows): #4577 `f9240ac3b` (F3-OIDC-SECRET: `core/config` binds a list entry's `secrets.Ref`, each OIDC `client_secret` declared; F3-02 does not wait on it any more); flake and test fixes #4585 `084774a69` (events drop-warning ordering), #4589 `798d47018` (perimeter health timestamp) and #4612 `a4d9d752b` (the cutover drill selftest closes its store when its mutation skips).

Side PRs 2026-11-12 (not plan rows): #4612 `a4d9d752b` (drill selftest Pebble teardown flake), #4626 `a27523523`, #4633 `144945b8a` and #4639 `5ad7f69b0` (providerhttp scrub-linearity test, ending in a deterministic work count), #4642 `4fc626bb1` (CodeQL alloc-size bound in the books store), #4646 `2f65c4d6a` (core config `SectionCache`), #4649 `45f0b9792` (SSE reset test race), #4651 `8bff5521f` (providerhttp boot-read log flake), #4652 `415063838` and #4656 `2436cc92d` (core-ci 45-minute timeout, cache prefix fallback, cache saved on main pushes).

Note (2026-11-10, from the F2-01 follow-up and F3-01 reviews): `recoverAutoFetchFileOp` (`internal/server/file_io_pool.go`) still reads `config.AppConfig.WriteBackMetadata` directly on a file-I/O pool worker. That is outside the `afterListen` guard, and is recorded for the config-cutover row.

Merge queue: on since 2026-11-05 (repo ruleset 26660812, REBASE, ALLGREEN, no bypass actors). Required checks (11, all
GitHub Actions): Changes, TODO Fragment Headers, Interface Width Ratchet, Errcheck Ratchet, Deadcode Ratchet, Repo
Guards, Mock Freshness, Coverage Floor (PR gate), and from R1-02 `extraction-gates`, `vet-darwin`, `vet-integration`.
`e2e` is **not** required yet (owner decision 2026-11-06): its `pull_request` `paths:` filter leaves docs-only PRs with
no E2E status; R1-05 edits e2e.yml. Woodpecker statuses are not required, so a PR can merge with them red. Enqueue with
the GraphQL `enqueuePullRequest` mutation: `gh pr merge` no longer enqueues.

Move windows (09 §9.2.10): the owner directed on 2026-11-06 that move rows (R1-01, R1-07, R1-10, R1-09, R1-08, …)
start as soon as their dependencies merge, announced on #4382, still running alone over the packages they move.

## Blockers

None for agents. R0 complete (6/6). R1 complete (37/37 rows merged): the 32 listed through R1-24 plus R1-25, R1-26, R1-27, R1-28 and R1-31. The owner action from R1-27 (host.conf and the root-owned rollback helpers) is done, verified on the host 2026-12-05.

Open owner item (2026-11-10): F2-06's storage DataStep seam was built under a STOP override (the brief's STOP condition was overridden to land it). The owner's after-the-fact sign-off on that seam is open; it is recorded here and is not decided by the agents.

Pending brief notes (2026-11-10), for briefs that agents are working from now and are therefore not edited here; the coordinator folds each in when the brief is next free:

- F4-02 brief line 42: `authz.ForSystem(perms)` is now `authz.ForSystem(cat, perms)` (from the #4568 re-verify; the F4-09 brief is already synced).
- F4-02 seams from F4-09: refuse nil or empty key scopes before `Compile`, and `auth` must never export a wrapper around the privileged constructors (`AuthDisabled`, `ForSystem`).
- F2-03: add a Coordinator addition: spec 5T.3 needs `RunStore` readers for marks and strikes, and they are to land before F2-03 (found in the F2-02 re-verify).
- Spec drift to note: 05-authn §3.2 still names `authsys.Principal`, found in the F4-09 re-verify; the spec text is to be reconciled.
- F3-03 follow-up #4576 is merged. The core/config engine PR for an OIDC `Ref` in a list value is #4577 (not a plan row), in review fixes.

Owner 2026-11-07: no owner gates and no burn-in periods; finish the refactor as fast as possible. **Superseded in part on 2026-11-16** (see Direction): product work comes first, all seven flips are on hold, at most 3 agents work on dark rows, and dark rows use the lighter review tier; "no owner gates and no burn-in" stands. Woodpecker runs only staticcheck and test-native-taglib from #4439 on; PRs gate on the GitHub test shards.

## Next action

Status 2026-11-17: since the 2026-11-14 status below, W40 merged 9 plan rows: F4-07 (#4668) and F8-03 (#4658) on 2026-11-15, F5-06, F5-07, F5-08, F5-09, F5-10 and F5-11 together as #4678 on 2026-11-16, and F8-03b (#4679) on 2026-11-17; the eight PRs listed there as in review are resolved (F4-07 and F8-03 merged; #4669, #4660, #4663, #4667, #4665 and #4664 closed and superseded by #4678). Plan rows merged: 98 of 128 agent briefs (30 remaining); the four owner checkpoints with a table row are recorded (see Direction for the exact counts). F8-03b (#4679) and the side PR #4683 (the live job write table) merged on 2026-11-17 01:42 and 01:45 EST. By the owner's 2026-11-16 direction all seven flips are on hold, at most 3 agents work on dark platform rows, F9 moved to R3, and the F5-18 split proposal is `F5-18-prep-split-proposal.md`. Still held: F3-08 (`RELEASE_FREEZE`) and the R1-27 owner action (host.conf and the root-owned rollback helpers). In plain terms: six more of the old maintenance jobs now have switched-off new versions, plus health and access-reach checks; nothing users see has changed, and the switch-overs wait until the owner lifts the hold.

Before W40: Status 2026-11-14: W39 merged 2 plan rows on 2026-11-13: F7-05 (#4662) and F5-15 (#4659). In review, not merged: 8 PRs (#4669 F5-06, #4660 F5-08, #4663 F5-07, #4667 F5-09, #4665 F5-10, #4664 F5-11, #4668 F4-07 and #4658 F8-03). F5-19 waited on F5-15, which is now merged. Still held: F3-08 (`RELEASE_FREEZE`) and the R1-27 owner action (host.conf and the root-owned rollback helpers). In plain terms: two more dark building blocks (notifications and the system-log journal) are in; nothing users see has changed.

Before W39: Status 2026-11-13 01:40 EST: W38 (the 11-12 batch) merged 14 plan rows: F4-05, F7-02, F2-16, F3-06, F7-07, F4-11, F5-01, F6-02, F5-02, F7-06, F4-06, F6-01, F8-01 and F7-03, with follow-ups #4625, #4628, #4629, #4641, #4643, #4645 and #4647. Deployed twice on 2026-11-12 with `make deploy-debug`: 03:08 EST at `024ba0c4a` and 15:28 EST at `bfb2d4fc6` (health 200). Main has moved past the last deploy by F7-03 (#4655) and #4656. Being built now: 8 rows (F5-15, F7-05, F4-07, F8-03 and F5-06 to F5-09). Next ready: F5-10, F5-11, F5-12, F5-04, F5-05, F5-13, F5-16, F9-01 and F6-04. F5-19 waits on F5-15. Still held: F3-08 (`RELEASE_FREEZE`) and the R1-27 owner action (host.conf and the root-owned rollback helpers). In plain terms: the remaining dark building blocks (AI routing, backup, outbox, library, search index) are in, and the old maintenance and repair jobs are being moved onto the new task system; nothing users see has changed.

Before W38: W27 progress: 14 plan rows merged (F2-03, F4-02, F4-02b, F2-15, F2-17, F3-02, F7-01, F3-04, F2-04, F7-04, F2-11, F2-05, F4-03 and F7-10), with follow-ups #4584, #4594, #4597, #4604 and #4607 and side PRs #4577, #4582, #4585, #4589 and #4612. Deployed 2026-11-11 19:07 EST from main `a4d9d752b` with `make deploy-debug`; the service came up active with NRestarts=0. In review: 3 PRs (#4605 F4-11, #4610 F7-02, #4611 F3-06). Being built: 4 rows (F4-05, F7-06, F7-07 and F2-16). The R1-27 owner action (host.conf and the root-owned rollback helpers) is still pending, and the owner's after-the-fact sign-off on F2-06's DataStep seam is open (see Blockers). In plain terms: W27 adds more dark building blocks (the task executor and scheduler, core sign-in and OIDC, the integrations registry and the storage cutover machinery); nothing users see has changed.

Before W27: W26 is merged, 6 of 6 (F3-05, F4-09, F2-02, F2-14, F3-03 and F2-06, with follow-ups #4570 and #4576), and deployed 2026-11-10 from main `cfc281eb3` with `make deploy-debug`; the service came up active with NRestarts=0. OWNER-04 is answered (https://github.com/falkcorp/audiobook-organizer/issues/4382#issuecomment-6781137669). W27 is in progress: F2-03, F4-02, F2-15 and F2-17 (#4578), plus #4577 (OIDC `client_secret`). F3-02 waits on #4577. The owner's after-the-fact sign-off on F2-06's DataStep seam is open (see Blockers). The R1-27 owner action (host.conf and the root-owned rollback helpers) is still pending. In plain terms: W26 adds more dark building blocks (the Basic gate, authorization checks, the task stores, core secrets and the data-migration runner); nothing users see has changed.

Before W26: W25 is merged, 4 of 4 (F2-01, F2-13, F3-01 and F4-01), and deployed 2026-11-10 (main `a371841d1`, `make deploy-debug` at 15:42 EST; active, NRestarts=0, `/health` ready after a 143 s warm-up). W26 is in progress: F2-02, F2-06, F3-03, F3-05 and F4-09, all dispatched 15:50 EST. F2-14 still waits for OWNER-04, the owner's read-only production counts. The R1-27 owner action (host.conf and the root-owned rollback helpers) is still pending. In plain terms: W25 adds more dark building blocks (the task API kit, the R2 corpus overlay, core RBAC and the core config engine); nothing users see has changed.

Before W25: W24 (the first F2 wave) is merged, 7 of 7, and deployed 2026-11-10. Next is W25: F2-01, F2-13, F3-01 (inside an announced move window over `internal/config/`, `internal/arch/layering_test.go` and `scripts/ci/short_test_weights.json`) and F4-01. F2-14 waits for OWNER-04, the owner's read-only production counts. The F2-12 follow-up (answer normalization and lapse guards) lands before F2-15. The deadcode ratchet carries staged entries for F2-07, F2-08, F2-09, F2-10 and F4-04 until their boot rows wire them. The R1-27 owner action is still pending. In plain terms: the first set of R2 building blocks is in production, switched off.

Before W24: R1 is released as v0.224.0 and deployed (OWNER-03, 2026-11-10), and `RELEASE_FREEZE` is cleared. Next is the W24 wave: F2-07, F2-08, F2-09, F2-10, F2-12, F4-04 and F4-10, landing dark (no route, schedule or stored row changes), plus OWNER-04, the owner's read-only production counts, which F2-14 and F3-07 wait for. The R1-27 owner action (host.conf and the root-owned rollback helpers) is still pending. In plain terms: R1 is a published release running in production; the next stage builds R2's pieces switched off.

On 2026-11-09 all R1 rows were merged (37 of 37); next was OWNER-03, the owner's R1 release cut: read P12 (disk headroom, because the first R1 boot takes a checkpoint), cut R1 with its release-note lines, deploy, optionally smoke-run, and clear `RELEASE_FREEZE`. Every F2 task and OWNER-04 depend on it. The owner also finishes the R1-27 action first (host.conf and the root-owned rollback helpers). In plain terms: the new storage, offline restore and the deploy and rollback tooling are in place and deployed; nothing users see has changed.

The notes below are the earlier history of this section.

W13 merged 2026-11-07: R1-14 (legacy mount and manifest). In progress in parallel: R1-15 (T4, composition root; its STOP on the measured 51–77 s production shutdown was answered by moving the HNSW snapshot export off the stop path and closing SSE streams before the drain), R1-20 (T4, storage engine, dark; review NOT MERGEABLE with 4 BLOCKERs, being fixed), R1-21 (T4, stacked on R1-20), R1-37 (T3, coretest harness) and R1-33 (T1, draft #4456, waits on R1-15 for its serve wire). Next after R1-15: R1-16, R1-17, R1-18, R1-34. In plain terms: the old web routes now run behind the new framework's router; nothing users see has changed.

W14 to W27 merged 2026-11-08 and 2026-11-09: R1-37, R1-20, R1-15, R1-16, R1-33, R1-34, R1-21, R1-18, R1-17, R1-19, R1-30, R1-06, R1-23 and R1-24. R1-25, R1-26, R1-27, R1-28 and R1-31 then merged on 2026-11-09 (W28 to W32). As of 2026-11-09 11:30 EST they were in flight: R1-25 on round 7, R1-27 and R1-28 as stacked drafts, R1-26 waiting on R1-25, R1-31 last.

The R1-15 follow-up (HNSW clean-stop marker) merged as #4512 `0aa7d519c` on 2026-11-09 at 07:40 EST and was deployed at 07:45; it supersedes #4496, #4506 and #4476, and ports the earlier work onto core storage. It is not a plan row, so the R1 count is unchanged. The deploy hold between R1-23 and R1-24 is over: both are merged and were deployed together (W27).

R1-23's deferred step 3 (engine re-home into core, the `database.Store` split, the Pebble collector move) and its kernel write gate (D14) become follow-up rows; its review confirmed no remaining R1 row depends on them. In plain terms: the server now starts, stops, logs and serves its web surface through the new framework, and reports its build identity; the new storage engine is built but not switched on yet.

Side PRs 2026-11-07 (not plan rows): CI flake fixes #4427, #4428, #4429, #4431 (memdb/Pebble listing tie-break), #4432;
CI bot app migration #4423 and github-common repin #4426 `6e7958c05`; Woodpecker cut to unique jobs #4439.

Side PR 2026-11-09 (not a plan row): #4508 `df3bd0449` (CI retry and prefetch: the R0 archive download retries transient errors, the Dockerfiles' curl calls fail and retry on HTTP errors, and the R0 archive is prefetched so `TestR0OpensR1Store` makes no CI download).
