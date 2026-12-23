<!-- file: docs/agent-tasks/abs-sync/README.md -->
<!-- guid: 7b287737-c26b-4b06-abb2-52d222ec0bcf -->

# abs-sync — Audiobookshelf-compatible sync API

Implementation workstream for [`docs/specs/2026-07-29-abs-sync-api-design.md`](../../specs/2026-07-29-abs-sync-api-design.md).
Read **§1.7–1.9** of that spec before any task — the client contract is empirical
(derived from a real ABS 2.36.0 server plus source audits of AudioBooth and Absorb),
**not** from the published ABS docs, which are formally abandoned.

**Target clients: AudioBooth (primary) + Absorb (secondary) only** (§1.9). Both are open
source, so their behavior is auditable and re-auditable. Other clients do not constrain
the design.

## Status at HEAD (verified 2026-12-23, `b6c833481`)

Every task was re-checked against the code, its tests and the merged PRs, not against
the briefs. **11 of 12 tasks are done; TASK-10 is partly done** (it shipped, then was
deleted as dead code because nothing called it). No task in this package is open for
implementation without an owner decision.

The briefs are **historical**. They name paths that have since moved:
`internal/database/` is now `internal/books/store/`, `internal/reconcile/itunes_heal.go`
was removed with the iTunes importer, and `dedup.MergeBooks` was deleted. Do not run their "START HERE" blocks.
TASK-11 and TASK-12 never had brief files.

| Task | Status | Evidence at HEAD |
|---|---|---|
| TASK-01 `sync_item` keyspace | **Done** (#2070) | `internal/books/store/pebble_store_syncid.go:153` `MintOrGetSyncID`, `:420` `RecordSyncMerge`, `:307` `ListSyncAliases`; tests in `pebble_store_syncid_test.go` |
| TASK-02 `sync_file` keyspace | **Done** (#2068) | `internal/books/store/pebble_store_syncfile.go:149` `MintOrGetSyncFileIDs`, `:321` `RepointSyncFile`; served as `ino` by `internal/server/handlers/abs/mapper.go:264` |
| TASK-03 merge-follow hook | **Done** (#2074) | `internal/merge/sync_follow.go:89` `FollowMerge`, `:188` `moveLoserState` (redirect, progress and bookmark copy); `-race` exactly-once test in `internal/merge/sync_follow_concurrent_test.go` |
| TASK-04 sync-ID backfill | **Done** (`d427cdbcc`) | `internal/maintenance/jobs/backfill_sync_ids.go`: `ListBookIDs`, `taskkit.RunItems` with `Concurrency: BackfillConcurrency()` (NumCPU, `abs_backfill_reporter.go:25`); in the fix group at `internal/fixgroups/fixgroups.go:307`. `CanResume()` is false; the brief's "resumable" is met by an idempotent re-run (its acceptance criteria ask for a byte-identical no-op re-run). |
| TASK-05 ID-survival suite | **Done** (`e7d551b31`) | `internal/merge/sync_identity_survival_test.go` (rename, tagged move, retag, file replace, redirect-cycle, composed lifecycle). The merge scenarios are in `sync_follow_test.go`, and the untagged move is in `internal/scanner/sync_identity_move_test.go:48`. The file's comments name both. |
| TASK-06 chapter persistence | **Done** (#2069) | `internal/books/store/pebble_store_chapters.go:110,132,246`; `TestDeleteBook_CascadesChapters` (`pebble_store_chapters_test.go:148`) |
| TASK-07 chapters at scan time | **Done** (`77d6d4546`, `c0f98f186`) | `internal/scanner/process_file.go:277` `PersistChaptersForBook`, called from `scanner.go`; §5b and non-Pebble tests in `internal/scanner/chapter_persistence_test.go`. Stale stored sets are rejected at read time by `storedChaptersFit` (`internal/server/handlers/abs/mapper.go:404`), so a combine that adds files to a book does not serve outdated chapters; pinned by `TestLoadChapters_StoredSetMustFitTheFiles` (`internal/server/handlers/abs/item_fidelity_internal_test.go:36`). |
| TASK-08 progress-merge policy | **Done** (#2066) | `internal/syncapi/progress/policy.go`; used by `abs/play.go` (`MergeIncoming`, `AddListenedDelta`, `SetListenedCumulative`), `abs/progress.go` (`MergeExplicit`, `NextServerTimestampMs`), `abs/session_local_all.go` (`MergeOfflineReplay`). `MergeCombine` was deleted as unreachable in `9d3de60ac`: merges use the follow's furthest-position rule instead. |
| TASK-09 bookmarks | **Done** (`5edc7551a`) | `internal/syncapi/progress/bookmarks.go`, `internal/books/store/pebble_store_bookmarks.go`; the four ABS routes are in `internal/server/handlers/abs/bookmarks.go`. Merged items read the alias set (`bookmarks.go:223`) and merges copy bookmarks (`internal/merge/bookmark_copy.go:107`). One gap remains (see below). |
| TASK-10 DRM detection | **Partly done**: shipped, then deleted | #2067 added `internal/audioutil/drm.go`. `073b647bf` deleted it as an unreachable helper. Today `.aax`/`.aaxc` only get a MIME type (`abs/mapper.go:1012`). Wiring it in needs owner decisions; see below. |
| TASK-11 ABS auth core (no brief) | **Done** (`569da5687`) | `internal/server/absauth/config.go:38` 30-day access TTL; argon2id rehash at `abs/login.go:173`; fail-closed tests `TestABSAuth_InvalidAssertionIsHard401_NotFailOpen` and `..._DoesNotFallThroughToValidBearer` (`internal/server/middleware/absauth_test.go:249,274`). Every registered route is held to it by `TestEveryAuthedRoute_ForgedAssertionIsHard401` (`internal/server/handlers/abs/forged_assertion_routes_test.go`, added 2026-12-23), which also pins the nine routes that are public by design |
| TASK-12 identity gaps (no brief) | **Done** (#2074, TODO checked 2026-10-03) | `CombineBooks` follows the moved files and users (`internal/merge/service.go:2303`, `:2365`). The scanner's untagged move calls `followSyncIdentityOnVersionLink` (`internal/scanner/scanner.go:4841`). The hard-delete `dedup.MergeBooks` was deleted in `0e2887593`, and its only caller, the iTunes heal (`internal/reconcile/itunes_heal.go`), went with the iTunes importer in `e0c39d62b`. |

### Open, and why each one waits

- **TASK-10 wiring needs owner decisions.** The open TODO item, "ABS-SYNC: consolidate
  the two DRM detection paths", asks which detector is authoritative: the extension
  check, or `internal/diagnosis/probe.go`'s mediainfo `HasActiveDRM`. It also needs a
  stored place for an "unplayable, here's why" reason, which is a store-shape change.
  That TODO item still names `internal/audioutil/drm.go`, which no longer exists.
  Restoring `DetectDRM` without a caller would only recreate the dead code.
- **Bookmarks on a slice merge land at the wrong time.** This is TODO item "Merge
  bookmark copy should honour SliceMapping offset". When a fragment or leftover fixer
  retires a book that is a slice of the survivor (`merge.SliceMapping`), progress is
  shifted by the offset but bookmarks are not. Fixing only the copy is not enough:
  1. The ABS read path (`itemBookmarks` / `bookmarkDTOs` in
     `internal/server/handlers/abs/bookmarks.go`) also serves every alias's rows at their
     raw time. An offset copy would show up next to a raw-time ghost, and deleting one
     leaves the other.
  2. `CopyAliasBookmarks` copies from every alias of the survivor, and so does the
     repair in `internal/merge/repair_user_state.go:434`. A later ordinary merge or
     repair would copy the raw rows back.
  3. Moving the rows instead of copying them would break the undo guarantee
     documented at the top of `internal/merge/bookmark_copy.go`.

  A correct fix needs the slice offset stored with each redirect (`SyncItem` in
  `pebble_store_syncid.go:48` has no such field). That is a store-shape change, so it
  needs a prod-copy rehearsal. The pending-repair record's `Slice` does not help: it is
  deleted once the follow succeeds.

### Merge paths that retire a book (audited 2026-12-23)

"IDs survive merges" holds only if every path that retires a book carries its
listening state and ABS sync id to the book it joins.

- **`fs-regroup-xml`: fixed 2026-12-23.** Its retire soft-deleted fragment and
  duplicate shells with no follow and no `merged_into`. It now runs
  `FollowRetiredShell` (`internal/plugins/maintenance/fs_regroup_follow.go`) before the
  demote. What is still open there:
  1. Shells that runs **before** this fix retired keep their stranded state. The
     repair-merged-user-state op cannot find their survivor, because it resolves only
     through a sync redirect or `merged_into`. A one-off data repair would have to read
     the regroup's journal (`book_soft_delete` rows, note "merged into X" or
     "duplicate of X") and follow each shell. That is a data migration, so it needs an
     owner decision.
  2. The moved `book_file` rows' `sync_file` inos are not repointed (`CombineBooks`
     calls `merge.FollowFileMove`; this op does not). The file-reassign revert
     (`revertBookFileReassign`) does not carry them back either, so adding the forward
     carry alone would leave a revert asymmetric. A client's cached per-file download
     URL can go stale after a regroup.
  3. The survivor is the richest member, not always chapter 1. Its own saved position
     was in its single-chapter timeline and is not shifted into the combined book's.
- **`dedup-books` (`internal/maintenance/jobs/dedup_books.go`): open.**
  `ddMergeDuplicateBookSim` moves files, external ids and tags to the keeper, then
  soft-deletes the dup with no follow. The fix is a whole-book carry before
  `ddRetireMergedDup`: `merge.CarryStateBeforeHardDelete` (all or nothing, records the
  redirect) plus `merge.FollowFileMove` for the moved rows. Its cost is lock order:
  that carry takes `merge.LockMergeRMW`, and the job already holds the pair's
  `booklock.HoldGroups` stripes. Its `jobTraces` entry also has to list every store
  method the carry reaches, which `TestJobWrites_TraceMatchesCode` checks. The job is
  unjournaled, so there is no revert to keep symmetric.
- **`purge-unknown-author-duplicates` (`internal/maintenance/jobs/purge_ua_duplicates.go:206`):
  open.** Each UA duplicate is soft-deleted through `ModifyBook` with no follow. Its
  "twin" is matched per file and can be ambiguous. It needs an owner decision: follow
  only when one twin holds every file, and otherwise refuse a duplicate that has
  progress (the `chapter_groups_blockers.go` precedent).
- **`retired-versions` apply: not a gap.** It works on books that are already trashed
  and sets `merged_into_book_id`, which is what lets repair-merged-user-state move their
  state.
- **The primary switch** keeps each book's own sync id. A client holding the old
  primary's item id still opens that book (`lookupItemRef` and `resolveItemAs` in
  `internal/server/handlers/abs/item_ref.go` do not gate on primary), and its progress
  writes land there. Nothing is lost, but the listed primary does not show that
  progress. Whether a primary switch should redirect is a product decision.

## Already shipped (do not redo)

| Merged | What |
|---|---|
| #2062 | Design spec, Phase 0 plan, client audit, ABS 2.36.0 Docker oracle, 22 golden fixtures |
| #2063 | `internal/syncapi/conformance` — presence-and-type differ (the merge gate for DTO work) |
| #2064 | `internal/audioutil` — `ProbeChapters`, `CumulativeOffsets`, `SynthesizeChapters`, `ShiftChapters` |
| #2065 | `internal/httputil` — `ServeFileWithRange` (206/416/If-Range/suffix ranges, verified on a real 115 MB m4b) |
| #2070 | `sync_item` keyspace — durable 36-char UUID identity, redirect-chain resolution (TASK-01) |
| #2068 | `sync_file` keyspace — durable per-file IDs for ABS `ino` (TASK-02) |
| #2069 | Persisted `Chapter` type + Pebble keyspace + `DeleteBook` cascade (TASK-06) |

## Waves and file ownership

Waves exist to prevent same-file collisions. **Tasks in the same wave never touch the
same file.** The two hard rules, learned from prior sweeps:

1. **Nobody edits `internal/database/store.go`.** Every new type goes in its own new file.
2. **Only TASK-11 may touch `go.mod`/`go.sum`.** No other task adds a dependency.

| Wave | Tasks | Owns (exclusive) | Depends on |
|---|---|---|---|
| **1** | TASK-01 | `internal/database/pebble_store_syncid.go` (+`_test`) | — |
| **1** | TASK-02 | `internal/database/pebble_store_syncfile.go` (+`_test`) | — |
| **1** | TASK-06 | `internal/database/pebble_store_chapters.go` (+`_test`) | — |
| **1** | TASK-08 | `internal/syncapi/progress/` (new pkg, pure) | — |
| **1** | TASK-10 | `internal/audioutil/drm.go` (+`_test`) | — |
| **2** | TASK-03 | `internal/merge/**` (merge-follow hook) | 01 |
| **2** | TASK-07 | `internal/scanner/process_file.go` | 06 |
| **2** | TASK-09 | `internal/syncapi/progress/` (bookmarks) | 08 |
| **3** | TASK-04 | new op file under `internal/operations/` or `internal/maintenance/` | 01, 02 |
| **3** | TASK-05 | `*_test.go` only (survival suite) | 01, 02, 03 |
| **2** | TASK-12 | `internal/dedup/book_dedup.go`, `internal/merge/**` (CombineBooks), `internal/scanner/scanner.go` | 01, 02 |
| **4** | TASK-11 | `internal/server/**` ABS group, `go.mod` | — (header question RESOLVED, §1.9.3) |

Waves 1–3 are **independent of the auth question**. Wave 4 (auth) is **no longer gated** —
§1.9.3 resolved it: both target clients attach custom headers to `/status` and `/ping`, so
**every endpoint requires the Cloudflare service token** and the only bypass is the
cover/image endpoints (§1.9.5).

**All four waves have merged** (see "Status at HEAD" above). TASK-08 and TASK-10 merged
as #2066 and #2067 on 2026-07-30.

## Task index

| Task | Title | Effort | Tier |
|---|---|---|---|
| [TASK-01](TASK-01-syncitem-keyspace.md) | `sync_item` keyspace + 36-char UUID minting + reverse index | M | Sonnet |
| [TASK-02](TASK-02-syncfile-keyspace.md) | `sync_file` keyspace — durable per-file IDs for `ino` | M | Sonnet |
| [TASK-03](TASK-03-merge-follow-hook.md) | Merge-follow hook so IDs survive dedup merges | **L** | **Opus** |
| [TASK-04](TASK-04-syncid-backfill.md) | Idempotent sync-ID backfill over the existing library | M | Sonnet |
| [TASK-05](TASK-05-id-survival-tests.md) | ID-survival suite: move/rename/retag/merge/file-replace | M | Sonnet |
| [TASK-06](TASK-06-chapter-persistence.md) | Persisted `Chapter` type + Pebble keyspace + store methods | M | Sonnet |
| [TASK-07](TASK-07-scanner-chapter-hook.md) | Extract + persist chapters at scan time | M | Sonnet |
| [TASK-08](TASK-08-progress-merge-policy.md) | Pure progress-merge policy package | **L** | **Opus** |
| [TASK-09](TASK-09-bookmarks.md) | Bookmarks CRUD (no bookmark feature exists today) | M | Sonnet |
| [TASK-10](TASK-10-drm-detection.md) | DRM detection (AAX/AAXC) → unplayable-with-reason | S | Haiku |
| TASK-11 | ABS auth core — both credential modes | **L** | **Opus** |
| TASK-12 | Close identity gaps: `dedup.MergeBooks` (hard-delete), `CombineBooks`, untagged move | **L** | **Opus** |

## Non-negotiables for every task

- **File headers** carry `file:` and `guid:` only (CLAUDE.md, owner rule 2026-12-12); no
  `version` or `last-edited` lines.
- **TDD**: failing test first, run it, confirm it fails for the right reason, then implement.
- **Conventional commits**; worktree + PR per task; **never commit to main**; rebase/FF only.
- **PebbleDB is the only production DB** — implement store methods fully on `PebbleStore`.
- **Whole-library loops must use bounded worker pools** (`registry.RunItems` /
  `errgroup` + `SetLimit`), per the CLAUDE.md concurrency rule. Never a bare
  `for range books` doing per-item I/O.
- **Add a `changelog.d/` fragment** (CI gate `changelog-check.yml`), one per PR, unique filename.
- Module path is `github.com/falkcorp/audiobook-organizer` (**falkcorp**, not jdfalk).
- Verify with real pasted output: `go test <pkg> -race -count=1`, `go vet`, `gofmt -l`.

## The five findings that most constrain this work

Each was caught by auditing real clients, and each is a silent failure if violated:

1. **`libraryItemId` must be a 36-char UUID.** Absorb splits IDs by fixed offset
   `substring(0,36)` in seven places; our Book ULIDs are 26 chars (§1.7.1).
2. **Never paginate `user.mediaProgress`.** AudioBooth *deletes* local progress rows
   absent from the server's list — a truncated list destroys listening positions on
   every home-screen refresh (§1.8.1). **Data loss.**
3. **`timeListened` (on `/sync`) is a DELTA to add; `timeListening` (on
   `/session/local*`) is a CUMULATIVE set.** Reading the wrong key silently records
   zero listening time (§1.8.4).
4. **Omitting `lastUpdate` (ms epoch) makes the server permanently lose every
   conflict** — clients compare it against their own wall clock (§1.7.3).
5. **An empty `audioTracks: []` is worse than omitting the key** — `[]` defeats
   AudioBooth's local-track fallback and kills playback of already-downloaded books
   (§1.8.5).
