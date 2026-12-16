<!-- file: docs/agent-tasks/metadata-refresh/TASK-01-nightly-stale-refetch-and-upgrade-cap.md -->
<!-- guid: 862a4caf-b20e-443b-90af-72d3774aff2c -->

# TASK-01: Nightly automatic stale-candidate refetch + lift the 200-book metadata-upgrade cap

**Gate:** EXECUTE AUTONOMOUSLY. Worktree, PR (ready, not draft), admin-merge allowed (owner standing rule), then fix forward from post-merge CI. **Do not deploy.** Only the release thread deploys.
**Priority:** P1 · **Effort:** M · **Recommended:** Sonnet/Opus-class Go implementer · **Depends on:** none
**File ownership. Do NOT edit these files** (another thread, "Show metadata apply as a job", owns them right now): `internal/metafetch/candidate_pin.go`(+_test), `internal/util/transcript_match.go`(+_test), `internal/server/batch_apply_one.go`, `internal/server/batch_apply_op.go`, `internal/server/books_t7_deps.go`, `web/src/utils/applyResult.ts`, `web/src/components/layout/OperationsIndicator.tsx`, `core/web/packages/shell/src/layout/OperationsIndicatorFrame.tsx`, `web/src/components/review/lanes/useMetadataLane.ts`.

## ⛔ START HERE

```bash
REPO=/Users/jdfalk/repos/github.com/jdfalk/audiobook-organizer   # adjust to your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/nightly-stale-refetch" -b agent/nightly-stale-refetch origin/main
cd "$REPO/.worktrees/nightly-stale-refetch"
```
Read `CLAUDE.md` first (file headers are `file` + `guid` only; changelog via `changelog.d/` fragment; concurrency rules). Do NOT run `go work init`.

## Owner's ask (2026-12-16, own words)

> "The stale update doesn't seem to work if I run it, it does nothing or only hits 200 books, why ... isn't that just automatic like audible doesn't have a api limit overall so who cares if you refresh the metadata at night for those that are outdated"

## Facts measured on prod (v0.234.1, 2026-12-16)

- Review page summary: **8,625 stale** candidate rows (past `MetadataCacheTTL` = 30 days, `internal/books/store/iface_metadata.go:310`).
- **Nothing refetches stale rows automatically.** The scheduled `books.metadata.candidate-fetch` (key `candidate_fetch`, every 6h, params `{unfetched:true}`) selects only unfetched / identity-stale rows. `internal/server/metadata_candidate_unfetched.go` says on purpose (~line 151): a row merely past its TTL "is the stale-refetch's to re-ask (POST .../batch-fetch-candidates with stale)". The only stale path is the manual button: `POST /api/v1/metadata/batch-fetch-candidates {"stale":true}` → `internal/server/metadata_batch_candidates.go:91` → `handlers.StaleCachedBookIDs` (`internal/server/handlers/metadata_cache_stale.go:503`), `force=true`. That path is uncapped.
- **The "200 books" is `books.scheduler.metadata-upgrade`.** `internal/scheduler/extra_ops.go:159` calls `RunUpgrade(ctx, 200, progress)`, and `internal/metabatch/upgrade.go:223` defaults to 200. It runs once every 24h. Last run: checked 200, upgraded 0, skipped 197. At 200/day one lap of the library takes ~6 months. `applycap.Check(..., config.AppConfig.BulkApplyMaxItems)` (prod: 5,000) is the existing fail-safe on this applying op.
- Provider rate limiting already exists per source (core providerhttp token buckets; `metafetch.EnabledSourcesBudget()`, `candidateFetchLimiter` in `internal/server/metadata_candidate_op.go`), and daily quotas (Google Books 1,000/day) have a background/interactive split. **Reuse them. Add no new artificial cap.** Respect real 429/Retry-After through the existing client, and don't build a second limiter.
- The candidate-fetch op has `Timeout: 8h`, resume (`ResumeRestart` + checkpoint every 25 books) and a per-book in-flight guard (`activeCandidateFetchBookIDs`).

## What to build

### Part A: nightly stale refetch (automatic, all stale rows, no cap)

1. **Op param.** Add `Stale bool` (json `"stale"`) to `metabatch.FetchOpParams` (aliased as `metadataCandidateFetchOpParams`). In `candidateFetchCore` (`internal/server/metadata_candidate_op.go`), when `len(p.BookIDs)==0 && p.Stale`, resolve the set at RUN time with the same predicate the summary uses (`handlers.StaleCachedBookIDs`). Then:
   - drop retired books (`dropRetiredBookIDs`) and books already in another active fetch,
   - set `p.Force = true`, for the same reason the handler gives at line ~110,
   - persist the selection with `env.Checkpoint(p)` (and `Stale=false`) before the first fetch, exactly as the Unfetched branch does, so a resume never re-selects,
   - add a seam on `candidateFetchEnv.Store` (like `SelectUnfetched`) so tests can fake it.
   Reject `Stale` together with `Interactive`, as is done for Unfetched.
   Optionally make the HTTP handler's `{stale:true}` path enqueue `{stale:true}` instead of resolving in the handler. Only do that if the response can still report `book_count`. Otherwise leave the handler alone.
2. **Schedule it nightly.** `internal/books/schedules.go` maps ONE schedule per kind, and `candidate-fetch` already has the 6h unfetched schedule. Choose ONE design, justify it in the PR, and run the adversarial review below on that choice:
   - **(preferred) A new native kind** `books.metadata.stale-refetch` whose Run calls the shared candidate-fetch core with `{stale:true}`. It gets its own schedule key `stale_refetch` in `internal/books/config.go` (default: enabled, in the nightly maintenance window, or daily_at ~02:00 local if window membership doesn't fit). A new native-only kind needs ALL of the following (from project notes; verify):
     - a `kindList` entry
     - a `internal/books/task_ledger_kinds.go` entry
     - a `internal/books/task_start_corequirements.go` row (`reasonNoHEADStart` or the correct reason)
     - NOT `web/src/.../operationLabels.ts` (it holds only HEAD def ids, and a native-only key fails its test)
     - any HEAD-parity test's native-only allowlist
     - schedule parity/golden tests (`internal/books/schedule_parity_test.go`, `internal/scheduler/cadence_golden_test.go`, testdata goldens). Regenerate them with their documented commands. **Never hand-edit a golden to green** without understanding the diff.
   - (alternative) Keep one kind: make `candidate_fetch` a window member too (`WindowWhen`) and have its `ParamsFunc` send `{stale:true}` only for the window start. Only take this if core's Schedule lets params tell a window start from an interval tick. Don't change `core/` APIs for it, because core is being split into its own repo.
   - Running it at **night** matters, not just "periodically": a refetch replaces candidates, and the Review page then refuses applies with "reviewed candidate changed since it was shown". That happened to the owner today (90 of 99 refused). So never refetch stale rows on daytime ticks.
3. Overlap: if the nightly run is still going at the next fire, the scheduler must not start a second copy that refetches the same books. Check the core scheduler's running-kind behavior, and the per-book active-fetch guard. Add a test.

### Part B: metadata-upgrade cap

- Replace the hard-coded 200 (`internal/scheduler/extra_ops.go:159`, default in `upgrade.go:227`) with `config.AppConfig.BulkApplyMaxItems` (the existing fail-safe, 5,000 on prod), so each nightly run does up to that many books. The cursor already makes successive runs walk the whole library.
- This op REPLACES filled fields (owner decision 2026-09-27) through the applygate, so keep the `applycap.Check`. Don't remove the fail-safe; just stop under-using it. Make sure progress keeps reporting, and that a 5,000-book run fits its timeout. Check the op def's `Timeout` and raise it with justification if needed.
- Concurrency: `upgradeWorkers` already bounds the pool. Confirm it's sized per CLAUDE.md (network-bound: bounded, respects provider limits).

## Adversarial review (owner standing rule, REQUIRED before coding)

Write the chosen design (≤1 page) into the PR description. Before implementing, have an independent reviewer (a fresh agent that hasn't seen your reasoning, given only the design + file paths) attack it on at least these points, and answer each in the PR:
1. Google Books daily quota: does a forced 8,625-book refetch burn the 1,000/day background share and starve interactive searches? (The Unfetched path passes `GoogleCappedBookIDs`; the stale path doesn't.)
2. Known-empty rows: does `force` re-ask every provider for rows that answered empty <90 days ago? Is that wanted (owner: yes, refresh outdated), and is it bounded?
3. Long run vs the 8h `Timeout` and restarts (deploys restart prod): does resume work for a scheduled stale run?
4. Interaction with a running library scan / scan stand-down, and with the description/ASIN backfills.
5. Candidates replaced mid-review (the daytime-refusal problem above).
6. Does refetch actually unstick `identity_stale` rows? Note from the apply thread: books searched by transcript title keep the same source hash, so refetch does NOT clear identity_stale for them. That's out of scope here (the apply thread is fixing the gate). Don't claim it.

## Tests

- Unit: the op with `{stale:true}` resolves via the fake seam, forces, checkpoints the selection, skips retired and in-flight books, and rejects `interactive`.
- Schedule: the new key fires only in the nightly window/time; parity goldens updated with a reason.
- Upgrade: the run takes `BulkApplyMaxItems` books; `applycap` still refuses a limit above the cap.
- Run: `go build ./... && go vet ./internal/... && go test -short ./internal/server/... ./internal/books/... ./internal/scheduler/... ./internal/metabatch/...`. Then `make ci` if time allows.

## Deliverables

- One PR: code + tests + `changelog.d/nightly-stale-refetch.md` (headerless fragment) + a `todo.d` fragment only if something is left over.
- PR body: the design, the adversarial-review Q&A, the test list, and a note that it is NOT deployed.
- Report back: PR URL, what the nightly run's first-night book count is expected to be (~8,625), and any open question for the owner.
