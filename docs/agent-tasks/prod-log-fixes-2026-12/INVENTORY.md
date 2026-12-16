<!-- file: docs/agent-tasks/prod-log-fixes-2026-12/INVENTORY.md -->
<!-- guid: d7378e59-78d2-40d5-8e75-b9d82c0d16c4 -->

# Prod log inventory, 2026-12-16

Journal of `audiobook-organizer` on unimatrixzero, 2026-12-02 ~21:00 to 2026-12-16 ~12:01 EST:
5.9M lines. 603,825 non-INFO lines in 1,103 signatures: 601,416 WARN, 647 ERROR, 1,600 TagLib
stderr, 162 startup lines. No panics, fatals or OOM kills. Full per-group file (counts, first/last
seen, per-day, one raw line each, all 62 ERROR groups, 43 restarts):
`/Users/jdfalk/repos/ai/log-inventory-2026-12-16.md` on the owner's Mac (1.7 MB).

## Top groups and what to do

| # | Count | Level | Signature | Likely cause | Fix (task / TODO id) |
| - | ----: | ----- | --------- | ------------ | -------------------- |
| 1 | 217,928 | WARN | `Folder does not exist: <path>` (~20k/day) | a missing configured folder scanned every few seconds | TASK-04 `SCAN-FOLDER-MISSING-FLOOD` |
| 2 | 126,972 | WARN | activity `operation lookup failed ... context canceled` (124,906 on 12-16) | a context other than the request's is canceled; the bell polled at the live rate because the always-running outbox relay kept it "live" | TASK-02 `ACTIVITY-OPLOOKUP-CANCELED`; relay hidden in this PR |
| 3 | 89,554 | WARN | scanner `suspicious file (n bytes, threshold n)` | per-file warning on every scan | TASK-05 `SCANNER-LOG-NOISE` |
| 4 | 19,062 | WARN | scan-cache write-backs skipped, no book row | files with no book row re-hashed every scan (real CPU) | TASK-05 |
| 5 | 17,179 | WARN | metadata: both parsers failed, filename fallback | per-file, every scan | TASK-05 |
| 6 | 17,123 | WARN | dhowden/tag: no tags found | per-file, TagLib fallback | TASK-05 |
| 7 | 11,891 | WARN | ProbeChapters: No such file or directory | stopped after 12-12 14:25 deploy | none (fixed) |
| 8 | 10,854 | WARN | audiobook_service extract metadata: stat no such file | metadata read on paths that are gone | TASK-05 |
| 9 | 9,077 | WARN | organizeFile destination occupied by a file not proven this book's | same books blocked every scan | `ORGANIZE-OCCUPIED-AND-PATH-OWNER`, feeds TASK-03 |
| 10 | 6,190 | WARN | ProbeChapters: Is a directory | stopped after 12-12 14:25 | none (fixed) |
| 11 | 4,993 | WARN | scanner.ProcessFile tag read failed | per-file | TASK-05 |
| 12 | 4,604 | WARN | book-path-owner: moved onto path owned by live book | path collisions between books | `ORGANIZE-OCCUPIED-AND-PATH-OWNER` |
| 13 | 4,559 | WARN | dhowden/tag invalid content type | per-file | TASK-05 |
| 14 | 4,007 | WARN | dhowden/tag unhandled atom covr | per-file | TASK-05 |
| 15 | 3,469 | WARN | AI parse: candidate had no DB row | stopped after 12-08 | none (fixed) |

## Errors and other findings

- **Auto-organize ERROR every run** (426, ~40/day, still at 11:38 on 12-16), message contradicts itself
  ("failed for 996 book(s) ... all 2 books attempted (of 26 total)"): TASK-03 `AUTO-ORGANIZE-ALWAYS-FAILS`.
- **Canceled library scan logged as ERROR** (29, two on 12-16): TASK-06 `PROD-LOG-SMALL-FIXES`.
- **No version logged at boot**: 41 of 43 restarts can't be tied to a version. TASK-06.
- **R4 (v0.235.0, 12:03)**: first 4.5 min had 124 non-INFO lines, mostly metadata `identity_stale`
  gate blocks, one author-books-index reconcile failure, a slow review query; the metadata review list
  answers a dropped browser request with a 500. TASK-06.
- **Jobs with no logs or notices**: `core.outbox.relay` (hidden now), `memdb.build`. TASK-01
  `JOB-LOGS-NOTICES-AUDIT`, a whole-class audit.
- **Release job can't update CHANGELOG.md** (R2/R3/R4; PR #5393 collected notes by hand):
  `RELEASE-CHANGELOG-UPDATE`.
- **Host**: unclean stop 12-09 19:46 (no service stop logged); host back 12-10 19:40 but the journal
  only resumes 12-11 11:05, so 12-10 has no logs. Server-work project item, not this repo.

Task files: this folder (also copied to `/mnt/project-files/agent-tasks/prod-log-fixes-2026-12/`
for Claude project threads).
