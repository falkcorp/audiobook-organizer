<!-- file: TODO.md -->
<!-- version: 5.28.0 -->
<!-- guid: 8e7d5d79-394f-4c91-9c7c-fc4a3a4e84d2 -->
<!-- last-edited: 2026-04-26 -->

# Project TODO

Canonical index into every piece of outstanding work across the project.
Details live in the linked files; this file exists so anyone (you, me, a
future agent) can scan the entire workspace in one page.

**Sources indexed here:**
- [`docs/backlog-2026-04-10.md`](docs/backlog-2026-04-10.md) — 1725-line working list, ranked by category
- [`docs/superpowers/plans/`](docs/superpowers/plans/) — implementation plans per feature
- [`docs/superpowers/specs/`](docs/superpowers/specs/) — design specs per feature
- [`docs/implementation-guide.md`](docs/implementation-guide.md) — integration guide for open items
- Claude project memory at `~/.claude/projects/-Users-owner-repos-github-com-jdfalk-audiobook-organizer/memory/` — items still to graduate here

---

## 🎯 Current Status — April 16, 2026

**Library:** 10,891 books / 2,970 authors / 8,507 series (cleaned)
**Production:** PebbleDB, Linux, HTTPS at `192.0.2.30:8484`, mTLS bridge active
**Latest shipped release:** v0.210.0 (2026-04-16)
**In flight:** Backend foundations for 6 major features (see below)

---

## ✅ Recently Shipped — April 26, 2026

- [x] **Config persistence rewrite (PR #472)** — JSON round-trip replaces per-field registration; Google Books API key, AI options, and all settings now persist correctly

---

## 🛠️ Slash commands

- **`/parallel-sweep`** (project-scoped, [`.claude/commands/parallel-sweep.md`](.claude/commands/parallel-sweep.md)) — coordinated multi-task refactor sweep (≥3 mechanical tasks). Spec in [`docs/superpowers/specs/parallel-sweep.md`](docs/superpowers/specs/parallel-sweep.md).
- **`/ship`** (global, `~/.claude/commands/ship.md`) — push current branch, open PR, admin-merge with rebase/FF, pull the default branch, run `make deploy` if present. Standard ship-it pipeline; works in any repo.

## 🔧 CI / Release Infrastructure — Complete

- [x] Revert corrupted `release-go-action/action.yml`
- [x] `ghcommon/scripts/setup-ci-app.sh` — one-shot GitHub App creator + secret distributor
- [x] `ghcommon/reusable-release.yml` — stale draft + superseded-RC auto-cleanup on stable cuts
- [x] `ghcommon/reusable-release.yml` — keep-5 most-recent RCs policy (`RC_KEEP_COUNT`)
- [x] Create `jdfalk-ci-bot` GitHub App — done, secrets `CI_APP_ID` + `CI_APP_PRIVATE_KEY` present
- [x] Distribute secrets to repos — confirmed present on audiobook-organizer
- [x] Install App on target repos — working (releases use it for tag push)
- [x] `release-go-action/action.yml` — `github-token` input wired
- [x] `gha-release-go` — passes token through
- [x] `ghcommon/reusable-release.yml` — `create-github-app-token` wired
- [x] v0.207.0 through v0.213.0 all released successfully

---

## 📋 Backlog — [full file](docs/backlog-2026-04-10.md)

Statuses below reflect the current state including v0.206.0's shipped
work (many items marked "open" in the backlog file were quietly shipped
since it was last edited on 2026-04-11).

### 1. Dedup & Library Integrity — [section](docs/backlog-2026-04-10.md#1-dedup--library-integrity)

- [x] **1.1** `book_alternative_titles` schema + engine integration (#234)
- [x] **1.2** Duration-based similarity signal (shipped v0.206.0, commit `4c6139e`)
- [x] **1.3** Dedup scan as a real Operation (#227)
- [x] **1.4** LLM verdict auto-apply above confidence threshold (shipped v0.206.0, commit `28257a9`)
- [x] **1.5** Side-by-side metadata diff in cluster card (**M**) — MetadataDiffTable component #348
- [x] **1.6** Import-time collision preview (**M**) — #343
- [x] **1.7** Per-side "merge into this" quick action (#230)
- [x] **1.8** Smarter "split cluster" with edge preview (#233)
- [x] **1.9** Series-aware bulk merge (#232)
- [x] **1.10** Export dedup state as CSV/JSON (#231)

### 2. Known Bugs — all closed in #227

- [x] **2.1** Activity log compact "Everything (now)" returns 0
- [x] **2.2** Dedup scan isn't tracked in Operations (see 1.3)
- [x] **2.3** Dedup scan has no completion messages
- [x] **2.4** Directory organize has no cleanup on partial failure
- [x] **2.5** Scanner may double-count iTunes + organized paths as separate books
- [x] **2.6** `GetAllBooks` is O(n²) when called in a loop
- [x] **2.7** Auto-scan file watcher only watches one import path

### 3. Features — [section](docs/backlog-2026-04-10.md#3-features)

- [x] **3.1** Library centralization / `.versions/` layout (**L**) — 9/10 tasks (#296, #306, #315-#316, #324-#325, #337)
- [x] **3.2** Bulk organize undo via `operation_changes` (**M**) — 6/7 tasks (#318-#319, #326, #332)
- [x] **3.3** Bulk edit metadata across selected books (shipped v0.206.0)
- [x] **3.4** Smart playlists (**M**) — complete 9/9 (#307-#309, #338-#340)
- [x] **3.5** Cover art browse/restore UI (**S**) — #346
- [x] **3.6** Read/unread tracking (**M**) — complete 8/8 (#300, #303, #317, #331, #336)
- [x] **3.7** Multi-user support (**L**) — complete 8/8 (#292-#295, #313-#314, #322, #334)
- [ ] **3.8** Plex-style HTTP media server API (**L**)
- [ ] **3.9** LLM-based series detection and ordering (**M**)

### 4. Architecture / Future-Proofing — [section](docs/backlog-2026-04-10.md#4-architecture--future-proofing)

- [ ] **4.1** PostgreSQL research track (**XL**)
- [x] **4.2** Split the monolithic `server.go` (commit `c858ceb`)
- [x] **4.3** Move write-back queue to a durable outbox (**M**) — #344
- [x] **4.4** Replace `database.GlobalStore` package var with DI (**L**) — complete (#280-#291)
- [x] **4.5** Property-based tests for dedup engine (expanded to full codebase) (**M**) — complete (#357, #359, #361, #362, #363, #365, #366, #367, #368 — ~57 property tests across database / search / server / auth)
- [x] **4.6** Chaos tests for the embedding store under shutdown (**M**) — 7 tests: double-close, ops-after-close, concurrent write/read during close, mixed access, durability, WAL checkpoint
- [ ] **4.7** Per-workload store evaluation: Pebble vs SQLite vs PostgreSQL vs Go-native NoSQL (**L** research)
- [x] **4.8** Split the `database.Store` interface (ISP refactor) (**L**) — complete. Foundation + 3 proof-points + 8-PR sweep + doc closure: #372, #376, #379–#382, #387–#395. ~50 of 79 consumers migrated to narrow sub-interfaces. Six files remain on full `Store` as intentional wide consumers (server bootstrap, decorator, 4 hubs) — see [sweep plan Completion note](docs/superpowers/plans/2026-04-17-store-iface-sweep.md) for the rationale.
- [x] **4.9** Eliminate remaining package globals (DI Phase 2) (**M**) — 10 globals replaced with interface injection + Server fields (#386)
- [x] **4.10** Service-layer unit tests with mock stores (**L**) — ~300 new tests across merge, dedup, metafetch, activity, versions, AudiobookService, BatchService, ScanService, config (96.7%), scanner (81.7%); overall coverage ~48%
- [x] **4.11** Split `internal/server` into sub-packages (**XL**) — 7 extractions: activity, merge, versions, dedup, diagnostics, metafetch + organizer expansion; ~17K LOC extracted (#398)
- [x] **4.12** Extract iTunes integration into `internal/itunes` (**L**) — complete (3 PRs, Apr 18-20 2026). `internal/itunes/service/` ≈ 5K LOC; server iTunes surface ≈ 800 LOC pure handlers with disabled-mode guard.
- [ ] **4.13** Comprehensive iTunes test suite (**L**) — after 4.12 extraction, add exhaustive unit tests: mock store tests for every service method, error path coverage, edge cases (empty library, corrupt XML, concurrent sync), position sync, writeback batcher, path reconciliation, track provisioning; target 80%+ coverage on the extracted package
- [ ] **4.17** Audit divergent fetch-path code and unify behind shared helpers (**M**) — `bulkFetchMetadata` in `metadata_handlers.go` re-implements the source-chain loop, scoring, and cache logic that `metafetch.Service.FetchMetadataForBook` already owns. Also: TTL-check snippets are copy-pasted in `bulkFetchMetadata` and `service.go`. Goal: single `FetchMetadataForBook(ctx, bookID, opts)` call path so all cache/retry/scoring behaviour is DRY; handlers become thin orchestrators. Audit all other handler/service pairs for similar divergence before implementing.
- [~] **4.14** Plugin system framework (**XL**) — V1: Plugin/EventBus/Registry/Router framework + Deluge migration; V2 (future): RPC subprocess plugins + webhook event delivery
- [x] **4.15** HTTP response envelope migration (**L**) — **complete** (PRs #425–#438, 10 PRs across 5 waves + pilot, Apr 23–24 2026). All handler files now use `RespondWith*` helpers from `internal/server/error_handler.go`. Success responses enveloped as `{"data": {...}}`; errors as `{"error","code","status"}`. `.data` unwrap lives in `web/src/services/*.ts` adapter layer — components never see the shape change. Parallel Haiku sub-agent dispatch proven effective: Waves 1-5 migrated ~800+ callsites across 24 handler files in ~1 session. Plan doc: [`docs/superpowers/plans/2026-04-23-envelope-migration-parallel.md`](superpowers/plans/2026-04-23-envelope-migration-parallel.md). Reusable pattern captured as the `parallel-refactor-sweep` user-global skill.
- [x] **4.16** `/parallel-sweep` slash command (**L**) — **complete** (9-step build, Apr 24-25 2026). Project-scope command + skill that drives the full sweep autonomously: worktree isolation, parallel child dispatch, PR + admin-merge with local-`make ci` gate, sibling-rebase loop with Sonnet/Opus conflict resolvers, resume across usage limits via persisted state file. Per-commit cherry-pick fallback (rebase/FF-only; no squash). 87/87 unit tests green. Two empirical spikes confirmed: PreToolUse hook does NOT fire for sub-agents (post-hoc `git status` is the load-bearing isolation barrier); Sonnet resolves trivial conflicts cleanly given the prompt. Plan: [`docs/superpowers/plans/2026-04-24-parallel-sweep-slash-command.md`](docs/superpowers/plans/2026-04-24-parallel-sweep-slash-command.md). User spec: [`docs/superpowers/specs/parallel-sweep.md`](docs/superpowers/specs/parallel-sweep.md). Future work: extract universal version to `~/.claude/commands/` after ~3 real sweeps. Future work: extract universal version to `~/.claude/commands/` after ~3 real sweeps.

> **Architecture cleanup notes for future work:**
> When touching these areas, narrow `database.Store` params to ISP sub-interfaces and extract remaining services as opportunities arise:
> - Extracted packages (`dedup`, `metafetch`, `organizer`, `merge`, `versions`, `activity`, `diagnostics`) still accept full `database.Store` — narrow to sub-interfaces (e.g., `BookReader`) when modifying constructors
> - **4.17** — Refactor `bulkFetchMetadata` (server/metadata_handlers.go) to delegate to `metafetch.Service.FetchMetadataForBook` per book — the handler duplicates the source-loop logic from the service and diverged (no cache, no ContextualSearch, simpler scoring, no retry variants). Centralizing removes two divergent copies of "try sources, score results, apply best". Also audit all handler/service pairs for similar TTL-check or source-chain duplication. Medium effort.

> - `TaskScheduler` still takes `*Server` — extract to `internal/schedule` once it accepts an interface instead
> - `maintenance_fixups.go` (3,654 LOC) — all methods on `*Server`, extract when feasible
> - `reconcile.go` (1,317 LOC) — cross-domain orchestration, extract when dependencies are clearer
> - `internal/server` handler tests cover 35.2% — add tests when modifying handlers

### 5. UX / DX Polish — [section](docs/backlog-2026-04-10.md#5-ux--dx-polish)

- [x] **5.1** Search inside the dedup tab (shipped v0.206.0, commit `191faa3`)
- [x] **5.2** "Similar books" lookup on BookDetail page (**S**) — #342
- [x] **5.3** Batch select in library view (**S**) — "Add to Playlist" batch action #345
- [x] **5.4** Better error messages on organize failures (#273)
- [x] **5.5** Dev mode "seed library" command (#274)
- [x] **5.6** Frontend test coverage baseline (**M**) — 22 test files / 160 tests: shared renderWithProviders + factories; component tests (SearchBar, ReadStatusChip, AddToPlaylistDialog, FilterSidebar); page tests (Playlists, Dashboard); CI: `make test-frontend`, `--run` flag, coverage thresholds
- [x] **5.7** API documentation (**M**) — OpenAPI 3.0.3 spec, 266 paths / 291 ops
- [x] **5.8** Regenerate ITL test fixtures after format work (**S**) — #348
- [x] **5.9** Enforce mockery-generated mocks via CI gate (commit `45492c3`)
- [x] **5.10** Fast-iteration backend test mode — `make test-short` + `testing.Short()` gates on 33 slow property tests (#384); `internal/server` drops from 760s → 63s

### 6. Integration / Ecosystem — [section](docs/backlog-2026-04-10.md#6-integration--ecosystem)

- [x] **6.1** Deluge `move_storage` integration (**M**) — #349
- [x] **6.2** Audnexus + Hardcover full integration (#7daef15)
- [x] **6.3** Tag writeback to iTunes via ITL updates (shipped previously)
- [ ] **6.4** ITL upload / download / partial export (**M**) — tasks 1-3 + 5 done (download, upload+validate, backup list+restore, frontend panel); task 4 (partial export) depends on 7.9

### 7. Tagging as Infrastructure — [section](docs/backlog-2026-04-10.md#7-tagging-as-infrastructure)

Underlying tag plumbing shipped in #244. Most items below are follow-ons
that layer on that foundation.

- [ ] **7.1** Tag-based policies / preference inheritance (**L**) — depends on 7.2
- [x] **7.2** Language filter in metadata review (shipped v0.206.0, commit `df6c9bd`)
- [x] **7.3** Metadata-apply tagging — source + language (shipped v0.206.0, commit `441fd43`)
- [x] **7.4** Google Books → Audible auto-upgrade maintenance job (shipped v0.206.0, commit `24201d4`)
- [x] **7.5** Metadata fetch caching (shipped v0.206.0, commit `2080c87`)
- [x] **7.6** Persistent review dialog + concurrent review during fetch (shipped v0.206.0, commit `1d2bf53`)
- [x] **7.7** Author and series tag HTTP endpoints (**M**) — #347; frontend UI remains
- [x] **7.8** System tag UX — visual distinction user vs system (shipped v0.206.0, commit `4dda739`)
- [ ] **7.9** Full iTunes library regenerate / rebuild (**L**) — diff-and-batch mode shipped (commit `286140d`); full rebuild-from-scratch mode remains
- [x] **7.10** Archive sweep for soft-deleted books (**M**) — #342
- [x] **7.11** Author/series merge — sync denormalized `book.AuthorID` (shipped v0.206.0, commit `f244824`)
- [x] **7.12** Organize rewrites file tags on every run even when unchanged (shipped v0.206.0, commit `2d4ad01`)

### 8. Out of Scope / Decide Later — [section](docs/backlog-2026-04-10.md#8-out-of-scope--decide-later)

Intentionally deferred. Captured here so they don't resurface as new ideas.

- iOS / Android companion app (scope explosion)
- WebDAV browse of the library (niche)
- RSS / Atom feed of new additions (niche)
- Notification system (Slack / Discord when scan completes) (rabbit hole)
- Cross-library federation (architecturally premature)
- Voice control / Alexa skill (out of focus)
- Audio preview in dedup tab — play first 30 seconds (requires streaming infra)
- "Recommended for you" based on listening history (no listening history store)
- Book recommendation engine (same)

---

## 🧠 From Memory — items not yet in the backlog file

These surfaced in later sessions and live only in Claude project memory.
Promote to `docs/backlog-2026-04-10.md` (or a successor) when touched.

### Graceful File Ops — 1 remaining gap

Full details: [`memory/project_graceful_file_ops.md`](../../.claude/projects/-Users-owner-repos-github-com-jdfalk-audiobook-organizer/memory/project_graceful_file_ops.md)

- [x] **GFO-1** UI indicator for in-flight file ops + `GET /api/v1/file-ops/pending` (#270)
- [x] **GFO-2** Per-book tracking key collision — moved to `pending_file_op:{bookID}:{opType}` (#270)
- [x] **GFO-3** Resumable ops — `bulk_write_back`, `isbn-enrichment`, `metadata-refresh` (#270), `reconcile_scan` (#272). ~13 cleanup/maintenance types still silently fail on restart but are low-impact.
- [x] **GFO-4** Phase checkpoints in apply pipeline — rename/tags/itunes phases skip on recovery
- [x] **GFO-5** `GET /operations/recent` ~900ms — fixed by replacing O(N²) bubble sort with `sort.Slice` (#270). Side-index deferred until benchmarks show it's needed.

### Bulk Metadata Review — Audible series format bug

Full details: [`memory/project_bulk_metadata_review.md`](../../.claude/projects/-Users-owner-repos-github-com-jdfalk-audiobook-organizer/memory/project_bulk_metadata_review.md)

- [x] **BMR-1** Audible "Series, Book N" baked into series field — `normalizeMetaSeries` now runs in `ApplyMetadataCandidate` too, not just the auto-fetch paths (#271)

### Design Spec Already Written (but not yet planned)

- [x] **DES-1** Bleve library search — complete 6/7 (#298, #301-#302, #311-#312, #321)
- [x] **DES-2** chromem-go embedding store — #351 (store impl + tests; dedup engine wiring follows)

### Per-feature LLM model knob (follow-up to aijobs batch migration)

- [ ] **AI-MODEL-1** Replace the hardcoded `gpt-5-mini` default in `NewOpenAIParser` (and the duplicated string in `dedup.Engine.RunLLMReview`) with per-feature config knobs: `DedupReviewModel`, `MetadataReviewModel`, `FilenameParseModel`, `CoverArtModel`, etc. Rationale: mechanical paths (filename/series parsing) can drop to `gpt-5-nano` for ~5× cost savings while semantic paths (dedup pair judgments, cover art) stay on `gpt-5-mini`. Batch API already gives us 50% off so this is pure margin. Orthogonal to the aijobs migration — open a separate PR once that one merges.

- [ ] **AI-BATCH-1** Migrate `OpenAIParser.ParseBatch` (openai_parser.go:271) and its scanner caller (scanner.go:657) to aijobs. Requires substantial refactor of scanner flow: currently results are applied synchronously within the scan loop before books are persisted to DB; async application needs book IDs persisted first. Design: extract ParseBatch application into scanner-level method (takes book IDs, not in-memory books slice), submit aijobs batch with byIndex map (filename index → book ID), register callback to apply verdicts. Deferred to follow-up PR due to scanner architecture scope. Task 2.2 marked it Interactive + added this TODO.

- [ ] **AI-BATCH-2** Migrate `OpenAIParser.ParseCoverArt` (openai_parser.go:364) and its caller in `resolveProductionAuthor` (entities_handlers.go:815) to aijobs. Requires decoupling result application from operation loop: currently ParseCoverArt is called synchronously within the background operation's book-processing loop, with results immediately applied to DB (create/update authors, set book associations). Async design: extract cover art extraction into operation, persist image bytes with tempfile ID, submit batch with image IDs, register callback to apply author lookups/updates once results arrive. Deferred to follow-up PR due to operation architecture scope. Task 2.3 deferred as out-of-scope; marked in allow-list with this TODO.

---

## 📚 Implementation Plans — [`docs/superpowers/plans/`](docs/superpowers/plans/)

Every plan in chronological order. ✅ = implemented, ⏳ = design done, plan written, not yet executed.

- [x] [2026-03-10 Central logger](docs/superpowers/plans/2026-03-10-central-logger.md)
- [x] [2026-03-10 Incremental scan](docs/superpowers/plans/2026-03-10-incremental-scan.md)
- [x] [2026-03-12 Unified maintenance window](docs/superpowers/plans/2026-03-12-unified-maintenance-window.md)
- [x] [2026-03-14 Diagnostics export](docs/superpowers/plans/2026-03-14-diagnostics-export.md)
- [x] [2026-03-18 Files & History redesign](docs/superpowers/plans/2026-03-18-files-history-redesign.md)
- [x] [2026-03-25 Unified activity log](docs/superpowers/plans/2026-03-25-unified-activity-log.md)
- [x] [2026-03-25 Unified activity page](docs/superpowers/plans/2026-03-25-unified-activity-page.md)
- [x] [2026-03-27 ITL parser rewrite](docs/superpowers/plans/2026-03-27-itl-parser-rewrite.md)
- [x] [2026-03-28 Book-files table](docs/superpowers/plans/2026-03-28-book-files-table.md)
- [x] [2026-04-05 mTLS bridge](docs/superpowers/plans/2026-04-05-mtls-bridge.md)
- [x] [2026-04-06 Bulk metadata review](docs/superpowers/plans/2026-04-06-bulk-metadata-review.md)
- [x] [2026-04-06 mTLS bridge repo extraction](docs/superpowers/plans/2026-04-06-mtls-bridge-repo-extraction.md)
- [x] [2026-04-09 Activity log compaction](docs/superpowers/plans/2026-04-09-activity-log-compaction.md)
- [x] [2026-04-09 Embedding dedup](docs/superpowers/plans/2026-04-09-embedding-dedup.md)
- [x] [2026-04-10 Metadata candidate scoring PR1](docs/superpowers/plans/2026-04-10-metadata-candidate-scoring-pr1.md)
- [x] [2026-04-10 Metadata candidate scoring PR2](docs/superpowers/plans/2026-04-10-metadata-candidate-scoring-pr2.md)
- ⏳ [2026-04-15 Library centralization](docs/superpowers/plans/2026-04-15-library-centralization.md) — tasks 1-9 done (deluge integration deferred)
- ⏳ [2026-04-15 Bulk organize undo](docs/superpowers/plans/2026-04-15-bulk-organize-undo.md) — tasks 1-6 done (torrent move_storage deferred)
- [x] [2026-04-15 Smart + static playlists](docs/superpowers/plans/2026-04-15-smart-and-static-playlists.md) — complete (9/9 tasks)
- [x] [2026-04-15 Read/unread tracking](docs/superpowers/plans/2026-04-15-read-unread-tracking.md) — complete (8/8 tasks)
- [x] [2026-04-15 Multi-user support](docs/superpowers/plans/2026-04-15-multi-user-support.md) — complete (8/8, OAuth deferred)
- ⏳ [2026-04-15 Bleve library search (DES-1)](docs/superpowers/plans/2026-04-15-bleve-library-search.md) — tasks 1-6 done (skeleton through frontend)
- [x] [2026-04-15 DI migration (4.4)](docs/superpowers/plans/2026-04-15-di-migration.md) — complete
- [x] [2026-04-23 Envelope migration (parallel) (4.15)](docs/superpowers/plans/2026-04-23-envelope-migration-parallel.md) — complete, all 24 handlers migrated (PRs #425–#438)

---

## 📐 Design Specs — [`docs/superpowers/specs/`](docs/superpowers/specs/)

- [2026-03-10 Central logger](docs/superpowers/specs/2026-03-10-central-logger-design.md)
- [2026-03-10 Incremental scan](docs/superpowers/specs/2026-03-10-incremental-scan-design.md)
- [2026-03-12 Unified maintenance window](docs/superpowers/specs/2026-03-12-unified-maintenance-window-design.md)
- [2026-03-14 Deferred iTunes updates](docs/superpowers/specs/2026-03-14-deferred-itunes-updates-design.md)
- [2026-03-14 Diagnostics export](docs/superpowers/specs/2026-03-14-diagnostics-export-design.md)
- [2026-03-15 External ID mapping](docs/superpowers/specs/2026-03-15-external-id-mapping-design.md)
- [2026-03-18 Files & History redesign](docs/superpowers/specs/2026-03-18-files-history-redesign.md)
- [2026-03-25 Unified activity log](docs/superpowers/specs/2026-03-25-unified-activity-log-design.md)
- [2026-03-25 Unified activity page](docs/superpowers/specs/2026-03-25-unified-activity-page-design.md)
- [2026-03-25 Unified change tracking](docs/superpowers/specs/2026-03-25-unified-change-tracking-design.md)
- [2026-03-27 ITL parser rewrite](docs/superpowers/specs/2026-03-27-itl-parser-rewrite-design.md)
- [2026-03-28 Book-files table](docs/superpowers/specs/2026-03-28-book-files-table-design.md)
- [2026-04-05 mTLS bridge](docs/superpowers/specs/2026-04-05-mtls-bridge-design.md)
- [2026-04-06 Bulk metadata review](docs/superpowers/specs/2026-04-06-bulk-metadata-review-design.md)
- [2026-04-06 mTLS bridge repo extraction](docs/superpowers/specs/2026-04-06-mtls-bridge-repo-extraction-design.md)
- [2026-04-09 Activity log compaction](docs/superpowers/specs/2026-04-09-activity-log-compaction-design.md)
- [2026-04-09 Embedding dedup](docs/superpowers/specs/2026-04-09-embedding-dedup-design.md)
- [2026-04-10 Metadata candidate scoring](docs/superpowers/specs/2026-04-10-metadata-candidate-scoring-design.md)
- [2026-04-11 Bleve library search](docs/superpowers/specs/2026-04-11-bleve-library-search.md) — design only, no plan yet
- [2026-04-11 chromem-go embedding store](docs/superpowers/specs/2026-04-11-chromem-go-embedding-store.md) — design only, no plan yet

---

## ✅ Recently Completed

### Session 24 (2026-04-26) — iTunes path repair

- New operation `POST /operations/itunes-path-repair` (PermScanTrigger gated). Three-tier resolution: tier A (PID → DB lookup), tier B (lazy embedded `AUDIOBOOK_ORGANIZER_ID` tag scan, single-pass `fsTagScanner`), tier C (fuzzy ranking via existing `matcher.ScoreMatch`, threshold 85, top-3 per missing track, never auto-applied).
- Apply mode (`?apply=true`) updates `BookFile.FilePath`/`ITunesPath` (or `Book.*` fallback), records `book_path_history` rows with `change_type="itunes_path_repair"`, and enqueues through the existing `WriteBackBatcher` so corrected locations ship in normal batched .itl writes.
- Each run drops a JSON report to `<RootDir>/reports/itunes-repair-<opID>.json` plus the same payload inline via `UpdateOperationResultData`.
- 18 new tests; safe-by-default (dry-run on first invocation and on resume).

### Session 23 (2026-04-25) — cache observability

- Cache metrics: every `internal/cache.Cache` instance + the DB-backed metadata_fetch / embedding caches now emit Prometheus counters/gauge/histogram (`audiobook_organizer_cache_*`).
- New endpoints: `GET /api/v1/cache/stats` (JSON aggregate), `GET /api/v1/cache/stats/keys?cache=<name>` (admin, key names only), `GET /api/v1/cache/stats/history` (persisted snapshots).
- Migration 53 + snapshotter goroutine writes `cache_stats_history` every 5 min; pruned at 30 days.
- Cache reworked to LRU + lazy expired-on-Get; `NewWithLimit` opts into capacity bound.
- Diagnostics page gains a Cache Stats panel (5s polling).

Follow-ups left open:
- Tune per-cache `maxEntries` defaults once we have a few days of history data.
- Add metadata_fetch TTL enforcement (entry.CachedAt vs configurable max-age) — file already has a comment to this effect; we can wire it to `RecordCacheMiss(reason="expired")` then.
- OTel migration (separate larger PR, when tracing becomes desirable).

### Sessions 21-22 (2026-04-16) — feature foundations + v0.209.0/v0.210.0

**60 PRs merged (#280-#340)** across two sessions + 3 releases (v0.209.0, v0.210.0, v0.211.0):

- **4.4 DI migration** — complete (#280-#291): replaced `database.GlobalStore` with constructor injection
- **3.7 Multi-user auth** — tasks 1-4, 6 (#292-#295, #299, #313-#314): schema, permissions, middleware, lockout, 247-route permission wiring
- **3.1 Library centralization** — tasks 1-4 (#296-#297, #306, #315-#316): BookVersion schema, `.versions/` fs ops, primary swap, fingerprint check
- **3.6 Read/unread tracking** — tasks 1-4 (#300, #303, #317): position/state schema, recomputation engine, HTTP endpoints, iTunes Bookmark sync
- **DES-1 Bleve search** — tasks 1-5 (#298, #301-#302, #311-#312): index, parser, translator, indexedStore decorator, endpoint routing
- **3.4 Playlists** — tasks 1-3 (#307-#309): UserPlaylist schema, smart evaluator, 9 HTTP endpoints
- **3.2 Undo** — tasks 3, 5 (#318-#319): undo engine, pre-flight conflict detection
- **Bug fixes**: Pebble prefix iteration slice aliasing (#318), go.mod tidy for release (#310)
- **Releases**: v0.209.0, v0.210.0 published

### Session 20 (2026-04-14) — operations infrastructure + UX cleanup

- **#270** Per-op file I/O tracking + resumable bulk ops (GFO-1, GFO-2, GFO-3 partial, GFO-5)
- **#271** Normalize "Series, Book N" out of Audible candidates (BMR-1)
- **#272** Make `reconcile_scan` resumable (GFO-3 final)
- **#273** Richer organize error messages with paths and remediation hints (5.4)
- **#274** `seed` subcommand for local dev libraries (5.5)

### v0.206.0 release (2026-04-13)

See [v0.206.0 release notes](https://github.com/jdfalk/audiobook-organizer/releases/tag/v0.206.0) for the full commit list. Highlights folded into §1, §3, §5, §7 above.

<details>
<summary>Session 12-19 archive — click to expand</summary>

### Bugs — Session 15 (March 25-27, 2026) — all fixed
- **B1** Author merge variant display — shows merge target + all variant names
- **B2** Tag extraction conflicting metadata — composer cleared on write
- **B3** Author/narrator swap — mitigated by B2; full fix needs metadata pipeline redesign (7.11 covered the worst of it)
- **B4** `series_index` not read back — already fixed (reads `SERIES_INDEX` / `MVIN`)
- **B5** 35 iTunes sync path errors — not a bug, files genuinely missing on disk
- **B6** File version separator too faint — thicker separator
- **B7** Book detail refresh after metadata — refresh button + auto-refresh after operations
- **B8** Write-back fails on multi-file books — globs audio files in directory

### P0 / P1 — all resolved
- **1** ISBN enrichment wrong matches — 60% length ratio fix validated
- **2** Preview Organize (single book) — built with step-by-step preview + Apply
- **3** Playlist system — assessed, needs brainstorming (tracked as 3.4 above)
- **4** Bulk "Save to Files" — `POST /api/v1/audiobooks/bulk-write-back`
- **5** Series dedup cleanup — `POST /api/v1/maintenance/cleanup-series`
- **6** "read by narrator" fix — `POST /api/v1/maintenance/fix-read-by-narrator` (dry-run default)
- **7** M4B conversion live test — local tests pass; production test user-gated

### P2 items 8-29 (April 6, 2026 session) — all fixed
Activity page mobile layout, adaptive refresh, version vs snapshot UI polish, compare snapshot wiring, background ISBN enrichment, copy-on-write TTL tuning, iTunes PID detail view, ITL write-back testing, TAG-DIAG cleanup, author/narrator swap full fix, library state badges, Vite chunk splitting, stale interrupted operations, sticky settings buttons, iTunes sync dialog pre-fill, iTunes sync from ITL directly, Force Import greyed out, ITL multi-file books, Files & History separate version boxes, show individual files, track PIDs sorted, XML function deprecation.

### Active P1 items 30-33 (April 6, 2026) — resolved or partial
- **30** Background file ops graceful tracking — persistent PebbleDB tracking + startup recovery. Five follow-up gaps captured under **GFO-1..5** above.
- **31** Resume interrupted metadata fetch on startup — saves book_ids as params, resumes remaining
- **32** Aggressive search/book result caching — list 30s, metadata search 30s
- **33** Batch apply separate requests per click — partially fixed (500ms debounce); true client-side queue still open

### CI/CD & Lint Fixes (April 6, 2026)
- **34** E2E test lint errors — 15 fixes across 12 files
- **35** Frontend lint warnings — proper types, targeted eslint-disable
- **36** GitHub Actions Node.js 20 deprecation — `setup-node` already at v6.3.0; transitive updates ongoing

### Data Cleanup (Session 12-13)
- Library: 68K → 10.9K books (84% reduction)
- Authors: 6K → 2.9K; series: 19K → 8.5K
- 15K same-path duplicates, 5K same-format duplicates, 2.9K unmatched organizer copies deleted
- 1.3K duplicate series merged, 7.3K empty series removed
- 2.3K empty authors removed
- 278 numeric title prefixes stripped
- 332 fake numeric series assignments removed
- All ULID version groups converted to `vg-` style
- All version groups have a primary version set

### Features — Session 12-13
- Diagnostics page (ZIP export, AI batch analysis, 4 categories, results review)
- External ID mapping (migration 34, 97K PID mappings, merge/delete/tombstone)
- Files & History tab (format-grouped trays, TagComparison, ChangeLog timeline)
- Background ISBN/ASIN enrichment after metadata apply
- Bulk batch-operations API (per-item update/delete/restore)
- Universal batch poller (routes by metadata tag)
- Deferred iTunes updates (migration 33, post-transcode hook)
- File path history (migration 35)
- Genre field (migration 36)
- Copy-on-write backups with TTL cleanup
- Revert buttons in ChangeLog (DB + file revert)

</details>
