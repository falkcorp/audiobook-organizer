<!-- file: docs/plans/2026-12-01-single-m4b-chapters-and-disk-reclaim.md -->
<!-- guid: 6c1f0b52-7d3a-4e8b-9a14-3f5e2b8d7c60 -->

# Real chapters, one clean m4b per book, and opt-in disk reclaim

Status: PLAN ONLY. Nothing here is built. Owner rulings of 2026-12-01 are binding;
the open questions in section 8 need an answer before the phase named next to each.
Revision 1.3.0 is an adversarial review: anchors re-verified against main `6185c78fa`,
synthetic-audio measurements added (Appendix A), and the data-loss paths found in
review closed or turned into owner questions (Appendix B lists what changed).

## 1. Goal

1. Every book has real chapter names and times, not one chapter per file or one
   chapter spanning a whole container.
2. A multi-file book (mp3 set, multi-file m4b) is converted to ONE new single m4b that
   carries the chapters and the applied metadata. The old version is moved to a
   soft-deleted state, never hard-deleted at conversion time.
3. Disk use shrinks: an opt-in, user-configurable cleanup removes the superseded
   copies and their torrent after a retention period, only when an audio fingerprint
   proves the new m4b holds the same recording as the old files.

The re-encode itself does not shrink anything: a 64 kb/s AAC m4b built from 64 kb/s
mp3s came out 2% LARGER in the measurement (Appendix A). Every byte reclaimed comes
from removing the superseded copies, so goal 3 depends entirely on section 3.8.

## 2. What exists today (verified 2026-12-01 against main `6185c78fa`)

`database` in the code is the import alias for `internal/books/store`; the old
`internal/database` path no longer exists.

| Area | Anchor | State |
|---|---|---|
| Provider fetch | `internal/metadata/audible.go` (`audibleProduct`, catalog `products` endpoint) | Reads title, authors, narrators, series, runtime, rating, categories. NO chapter field. Not fetched anywhere. |
| Chapter storage | `scanner.PersistChaptersForBook` (`internal/scanner/process_file.go:251`); `(*PebbleStore).GetChaptersForBook` / `SaveChaptersForBook` (`internal/books/store/pebble_store_chapters.go:40`, `:62`, key `chapters:<bookID>`) | `store.Chapter{ID, StartSec, EndSec, Title}` (`:23`) has NO source/provenance field. Chapters come only from markers probed in the file; `maintenance.chapters-backfill` (`internal/plugins/maintenance/chapters_backfill.go`, def at `:253`) probes the rest. |
| Read fallback | `internal/server/handlers/abs/mapper.go`: `loadChapters` (`:367`, called at `:299`) falls back to `audioutil.SynthesizeChapters` (`internal/audioutil/timeline.go:36`) at `:388` | With no stored chapters, ABS gets one chapter per file or one for the whole container. ABS reads files through `GetBookFiles` (`mapper.go:233`) then `database.OwnFolderFiles` (`internal/books/store/book_own_folder.go:191`). |
| Merge to m4b | `internal/transcode/transcode.go`: `TranscodeOpts` (`:37`, default 128 kb/s), `CollectInputFiles` (`:64`), `BuildConcatFile` (`:100`), `BuildChapterMetadata` (`:133`), `Transcode` (`:185`) | ALWAYS re-encodes to AAC (`-c:a aac`, `:285`, `:296`); there is no stream-copy path. Chapters are muxed in a second pass (`-map_chapters 1 -c copy`, `:369`) as one "Chapter N" per input file. Cover embedded when `CoverURL` is a local file (`:386`). Title/author/narrator/ASIN tags are NOT written. Live entry point is `headLibraryTranscode.Transcode` (`internal/server/library_core_ops.go:721`); the legacy `transcode` task kind is Dropped (`internal/books/cutover/kindrename/rules.go:285`). Sibling op that re-encodes IN PLACE: `maintenance.malformed-m4b-transcode` (`internal/plugins/maintenance/backfill.go:363`, ResumeAsk). |
| Versions | `internal/versions`: `CreateIngestVersion` (`ingest.go:248`, links an EXISTING `book_file` row, never creates one, `:37-47`), `LockTorrent` (`ingest.go:165`), `RunVersionSwap` (`swap.go:89`), `ResumeVersionSwap` (`swap_resume.go:599`), `MarkTrashed` (`lifecycle.go:163`), `PurgeVersion` / `PurgeVersionWithin` (`lifecycle.go:458`, `:597`), `CleanupTrashedVersions` (`lifecycle.go:1609`), `renameChecked` no-clobber rename (`rename_noreplace.go:33`) | Statuses (`internal/books/store/store.go:904-944`): pending, active, alt, swapping_in, swapping_out, trash, inactive_purged, blocked_for_redownload, retired, purging, purge_failed. There is NO superseded state. `trash` is auto-purged by the nightly cleanup after `TrashTTLDays = 14` (`lifecycle.go:66`). `PurgeVersion` deletes the files, KEEPS the `book_file` rows, ends `inactive_purged`, and leaves a file another row still names (`PurgeKept`). `retired` is refused by every transition (`lifecycle.go:37-42`). |
| Purge guard | `PurgeGuard` / `PurgeDecider` (`lifecycle.go:273-300`), implemented by `AudiobookService.VersionPurgeGuard` (`internal/audiobooks/purge_version_guard.go:27`) | Never deletes under an import path, the iTunes library or `.failed` (`:65`); refuses when the library root is not ready. |
| Re-import block | `versions.CheckFingerprint` (`internal/versions/fingerprint.go:39`) | NOT audio fingerprinting: matches a torrent hash or `book_file.file_hash` against purged/blocked versions so a removed download is not imported again. Works because purge keeps the rows. |
| Undo journal | `database.RecordOperationChange(s)` (`internal/books/store/change_type_class.go`, ~`:205`); new change types must be classified (`:45`, `:133`) or the write fails with `ErrUnclassifiedChangeType`; row type `OperationChange` (`store.go:640`) | Template for a journaled row delete: `dedupe_book_file_rows_crossfolder.go:269` (`book_file_delete`, full row JSON in `OldValue`). File BYTES cannot be undone; only rows and moves (`ChangeTypeBookFileMove`). |
| Fingerprints | `internal/fingerprint`: `WholeFileSimilarity` (`wholefile.go:187`, middle 80%, no shift), `HammingSimilarity` (`fpcalc.go:349`), `FuzzyMinSimilarity = 0.80` (`fpcalc.go:81`), `WindowSetSimilarity` (`window_similarity.go:86`, MEDIAN of slots), `bestShiftSimilarity` (`:215`, unexported), `FileWholeFingerprint` (`wholefile.go:68`, first 120 s only unless `FileFingerprintLength(path, 0)`), windows at 10/50/90% of each FILE (`window_plan.go`, pipeline `ffpcm-s16le-11025-mono/v1`) ; remote decode worker `internal/fingerprint/workerclient` | Whole-file and windowed Chromaprint comparison exist, but windows are planned per file, so they do not line up between a multi-file set and one m4b without new offset mapping. `internal/acoustid` is lookup only (`client.go:112`). |
| Deluge | `internal/deluge/client.go`: `TorrentDetail` with `Ratio` (`:78`, -1 when nothing downloaded), `SeedingTime` seconds (`:79`), `Files`, `SavePath`; `GetTorrentDetail` (`:392`); `RemoveTorrent(hash, removeData)` (`:483`, NO production caller yet); `ProtectedPathCache` (`protected_paths.go:84`, `IsProtected` `:127`); `MarkImportedInPlace` (`mark_in_place.go:81`) | Torrent ↔ file mapping is indirect: `book_file.DelugeHash` and `BookVersion.TorrentHash`; one live version per hash (`ErrTorrentLinkedElsewhere`). `ProtectedPathCache` marks EVERY path under a Deluge save path as protected while the torrent exists. In-place imports have no library copy: the library file IS the torrent file. |
| Reflink | `internal/fileops/reflink.go`: `Reflink` (`:64`), `ReflinkOrCopy` (`:75`, silently falls back to a full copy); `core/internal/libfs/reflink_{linux,darwin}.go` | There is NO shared-extent detection and no freed-bytes measurement anywhere (only a comment, `internal/organizer/collision.go:338`). |
| Config | `AppConfig` field in `internal/config/config.go` (example `KeptSweepApplyEnabled` `:1146`, accessor `:1894`), `factory_defaults.json` (CamelCase keys, `:154`), books `Config` (`internal/books/config.go`), cutover head tables (`internal/books/cutover/head_bind.go`, `head_config.go`, `rename_data.go`), settings read via `config.Facade.View()` (`internal/config/facade.go:92`) | No single registry; follow `RetireVersionsApplyEnabled` (`config.go:1128`) and the cutover golden test as the checklist. Keys are flat snake_case in JSON (`kept_sweep_apply_enabled`), not dotted. |
| Ops | `sdk.OperationDef` listed in `internal/plugins/maintenance/plugin.go:332`; native `tasks.RunItems` (`core/tasks/items.go:32`) with explicit `Parallelism` (`core/tasks/parallelism.go`) | Destructive ops are ResumeAsk (`backfill.go:359`). |
| Repo rules | CLAUDE.md / memory | NEVER delete `book_file` rows (repoint them). Do not free disk by deleting files unless the owner opted in. Prod applies go through the preview, 20-book sample, then apply gate. NO audio decodes on the production server (ffprobe is fine). |

## 3. Design

### 3.0 Where the work runs

Encoding, full decodes and fingerprinting are decodes, and decodes do not run on the
production server. The build (3.4) and verification (3.6) run on a decode worker (the
Macs), either as a new job type on the existing fingerprint worker
(`internal/fingerprint/workerclient`, which already leases jobs against a mounted
library) or a sibling worker using the same lease and mount checks. The server only
plans, records and moves. Measured cost per 10 h of audio on one Apple M1 Max core
(Appendix A): encode about 330 s, full decode 22 s, whole-file fingerprint 17 s.

### 3.1 Chapter source (phase 0 decides)

Candidates: Audnexus `/books/{asin}/chapters`, or Audible's own chapter data. Neither
is called today. The response shapes are UNVERIFIED; phase 0 fetches about 20 known
ASINs from each, records the shape, coverage and rate limits, and picks one. Check
specifically whether the response carries a total runtime, brand intro/outro
durations and an accuracy flag: validation (3.3) needs all three and must not assume
them. Chapters are keyed by ASIN, so books without an applied ASIN are out of scope
until the ASIN backfills (and #5143's file/folder ASIN extraction) have run.

### 3.2 Storage

`store.Chapter` has no provenance, so add one (`source`: `embedded` |
`provider:<name>` | `synthesized`, plus the ASIN and the fetch time), with a format
version. Provider chapters are stored beside, never over, `embedded` ones: the build
step chooses the set and records the choice. Cache the raw provider response (as the
metadata cache does) so a re-run does not re-fetch. The new key prefix is added to the
backup/restore and cutover prefix checks in the same PR.

### 3.3 Chapter validation before use

The new m4b is built from the old files, so its timeline is known exactly; the risk
here is a provider chapter set for a DIFFERENT EDITION (retail vs library cut,
abridged, intro/outro present or stripped). Rules:

- Compare against the DECODED duration of the input set, not the container header:
  mp3s without a gapless/Xing header report estimated durations that can be off by
  seconds. (Synthetic inputs agreed exactly; real rips are UNMEASURED.)
- Try the alignments the provider data allows: as given; shifted by minus the brand
  intro (intro stripped); total minus intro and outro. Accept the FIRST alignment where
  |provider total − decoded total| ≤ tolerance, record which one was used.
- Tolerance default is set in phase 0 from the sample (record the distribution of the
  differences), not guessed here. Abridged editions differ by minutes to hours, so any
  tolerance under about 30 s separates them; the hard case is library vs retail cuts
  that differ by a few seconds.
- Count ≥ 1; every title non-empty after trimming; offsets strictly increasing; no
  chapter shorter than 1 s; the last chapter ends within tolerance of the end.
- A mismatch is a REFUSAL recorded per book with the numbers, never a best-effort apply.
- Optional second check (phase 2 decides): a silence probe near a sample of interior
  boundaries. This is the only test that catches a set whose total matches but whose
  boundaries belong to another cut.

### 3.4 Build the single m4b

Extend `internal/transcode` (do not fork it):

- Input: the book's active `book_file` set in playback order (the same order ABS uses:
  disc, track, path; `mapper.go` sort after `OwnFolderFiles`), plus the chosen chapter
  list.
- Output: one `.m4b`, AAC, ffmetadata `[CHAPTER]` blocks built from the validated
  chapters (measured: written in the encode pass and read back by ffprobe to the
  millisecond, Appendix A, so the separate chapter pass is optional), cover art, and the
  applied tags (title, author, narrator, series, ASIN, year). Tags are NEW work:
  `Transcode` does not write them today; reuse the tagger's safe write
  (`internal/tagger/safe_write.go`) rather than a second tag writer.
- Single-file m4b/m4a books that already have the right audio only need chapters and
  tags: stream copy. That path does not exist in `Transcode` today (it always encodes)
  and must be added.
- Multi-file AAC sources: `-c copy` concat WORKS but logged "Non-monotonic DTS" at every
  file join and scored lower on the fingerprint (0.922 vs 0.965 for a re-encode,
  Appendix A), consistent with each part's encoder priming being kept at the joins.
  Default: re-encode; allow copy only if phase 3 shows no audible artefact at joins.
- mp3 sources: re-encode. Target bitrate is an owner question (8, item 5); never above
  the source bitrate.
- Durable steps, each recoverable after a crash (see 3.10):
  1. Record a build intent (book, version, input file ids and their sha256, chosen
     chapter set) BEFORE writing anything.
  2. Write to a temp name on the same filesystem that the scanner ignores (verify which
     suffix or folder the scanner skips; an orphan `.m4b` it can see would be imported
     as a new book).
  3. Verify: (a) a FULL decode with `-v error` producing no errors, (b) decoded duration
     within 0.25 s of the decoded input total (measured drift 0.025 s for 3 and for 40
     files), (c) chapter count and times read back equal the list, (d) the fingerprint
     gate (3.6). A header probe alone is NOT a check: a file cut to 70% of its bytes
     still reported the full duration and all chapters (Appendix A).
  4. Record the m4b's sha256, then `renameChecked` into place (no clobber).
  5. Create the `book_file` row, then `CreateIngestVersion` (row first, per `ingest.go`).
  6. Make it primary through `RunVersionSwap` (resumable by `ResumeVersionSwap`). Re-check
     the sha256 after the swap moves files.

### 3.5 Soft-delete the old version

The old version must NOT go to `trash`: `CleanupTrashedVersions` purges trash after 14
days with no fingerprint gate and no opt-in, which would break the default-off ruling.
Recommendation (owner question 8, item 8): a new status `superseded`, modelled on
`retired`, which every lifecycle transition refuses, so no TTL path can reach
`PurgeVersion`. The only exits are undo (swap back) and ONE dedicated transition,
`superseded → trash`, that only the cleanup op may take, inside its group lock, after
3.8 steps 1-4 pass, immediately followed by the purge (3.8 step 5). The
alternative, leaving it `alt` with a supersede record, is weaker: `alt` is a normal swap
target, so deleting the new version would silently swap the old one back in.

Also recorded: `superseded_at`, `superseded_by` (new version and file), the build
intent id, the fingerprint verdict and score, and the sha256 of every old file and of
the new m4b. Files stay on disk; `book_file` rows stay as they are; the action is in the
undo journal.

Hidden from the library and ABS: `GetBookFiles` excludes only `Retired` rows
(`internal/books/store/pebble_store_bookfiles.go:979`), not rows of a non-active version, and ABS builds its
track list from it. Phase 3 must show where non-active version rows are filtered today
(if anywhere) and, if they are not, add the filter in the store read
(`bookFilesForBook`), the way `Retired` is filtered, not in every reader. Exit criterion
of phase 3 checks it.

### 3.6 Fingerprint verification (gate for any removal)

What the gate is for: the new m4b was built from the old files, so the mapping between
them is exact by construction. The gate catches BUILD errors (truncation, wrong order,
a dropped, duplicated or wrong input file, a corrupt decode). It never compares two
separately acquired editions; that is chapter validation's job (3.3).

Design, from the measurements in Appendix A:

- Per source file i with decoded offset O_i and duration d_i in the m4b timeline,
  compare the fingerprint of file i with the m4b slice [O_i, O_i + d_i] using the
  shifted comparison (`bestShiftSimilarity`, exported or wrapped) with ±5 s shift.
  For long files compare windows at mapped offsets (at least one per 10 minutes) rather
  than three per book.
- Gate on the MINIMUM over all files (and windows), never the median or a whole-book
  score. Measured: a build with one file duplicated in place of another scored a
  per-file median of 0.963 (pass) and a minimum of 0.601 (fail); a whole-book score
  cannot see one bad file out of forty.
- Coverage check: compared frames ÷ expected frames ≥ 0.99 for every file, and the m4b's
  decoded duration check from 3.4 step 3. Measured: a truncated m4b scored 0.968 on
  shifted bit agreement over the part that survived; only the overlap ratio
  (906/1316 frames) or the duration exposes it.
- Threshold: provisional 0.85 on the per-file minimum (existing `FuzzyMinSimilarity` is
  0.80). Measured gap on synthetic speech: worst same-recording 0.922, best
  wrong-content 0.727. Phase 4 confirms on real audio, including low-bitrate sources and
  lossy-to-lossy re-encodes, and records the distribution.
- Pipeline: both sides go through the same decode chain (the window pipeline's 11025 Hz
  mono PCM into fpcalc, algorithm 2) and the same tool versions (`ToolsEquivalent`).
- Record per-file scores, the minimum, coverage and tool versions on the supersede
  record. A fail, a missing fingerprint, or a tool-version mismatch blocks cleanup and
  raises a review item.
- Cost: whole-file fingerprints of both sides add about 35 s per 10 h book on the
  decode worker, about 11% of the encode. Since the build decodes everything anyway, do
  full coverage; there is no reason to sample.

### 3.7 Configuration (all default OFF)

Flat keys, following `RetireVersionsApplyEnabled`:

- `reclaim_auto_cleanup_enabled` (bool, false).
- `reclaim_retention_days` (int; days after `superseded_at`; owner question 4).
- `reclaim_remove_torrents` (bool, false).
- `reclaim_min_seed_ratio` (float) and `reclaim_min_seed_days` (int); 0 ignores one.
  A `Ratio` of -1 (Deluge reports nothing downloaded) never satisfies a non-zero minimum.
- `reclaim_ledger_retention_days` (int, 0 = keep forever).
- `chapters_fetch_provider` (name), `chapters_duration_tolerance_sec`.

Removed from 1.2.0: `require_fingerprint_match`. The fingerprint gate is an owner
ruling, not a setting; there is no switch that turns it off.

Turning `reclaim_auto_cleanup_enabled` on does not apply anything by itself: the first
run after the switch flips is a preview, and apply needs the explicit apply run (3.8
step 6). Turning it off stops the next run; a run in progress finishes its current
torrent group and stops.

### 3.8 The cleanup op

A maintenance op, ResumeAsk (destructive), registered like its siblings in
`plugin.go`, using native `tasks.RunItems` with an explicit `Parallelism`.

Partitioning. One work item is a CONNECTED GROUP: books and torrents joined by shared
files (a book with files from two torrents joins both; a torrent with three books joins
all three). Groups are disjoint, so two workers never touch the same book, file or
torrent. Partitioning by book alone is not enough: two workers holding two books of one
torrent could both conclude "every book is processed" and both remove it. Each item also
takes `LockTorrent` for its hashes and the merge lock that `PurgeVersionWithin` already
waits for, so a scan, organise or dedup merge cannot interleave.

Per group past retention:

1. Re-verify. Every new m4b: still primary, file present, sha256 equals the recorded one;
   if the sha changed (a tag write or retag during retention), re-fingerprint the m4b
   against the recorded old-file fingerprints and re-gate. Every old file: present and
   sha256 equals the recorded one; if not, refuse the group (something touched it).
2. Resolve torrents from `TorrentDetail.Files` (`AbsPath`) matched against `book_file`
   paths, not from the version link alone (one live version per hash, so the database
   cannot list a torrent's books). Rule (owner question 8, item 9): every AUDIO file in
   the torrent maps to a verified superseded version; non-audio sidecars (cover, nfo,
   cue) are allowed; any unmapped audio blocks removal. The 1.2.0 wording "every file
   belongs to a superseded version" blocks forever on sidecars, and "every book
   processed" would delete audio that was never imported.
3. Seed gates: `Ratio` ≥ `reclaim_min_seed_ratio` AND `SeedingTime` ≥
   `reclaim_min_seed_days` (read fresh, not cached).
4. Write ledger entries in state `pending` (3.9) BEFORE removing anything.
5. Remove, by kind:
   - Torrent data: ONLY through `RemoveTorrent(hash, removeData=true)`. Never unlink
     files under a save path directly. (`ProtectedPathCache` protects every path under
     the save path of every active torrent, refreshed every 5 minutes, and save paths
     are usually folders shared by many torrents, so "skip if protected" from 1.2.0
     would never let the torrent side go.)
   - Library-side copy: the dedicated `superseded → trash` transition (3.5), then
     `PurgeVersionWithin` with the normal `VersionPurgeGuard`, called directly by the op
     (not left for the nightly trash sweep). The library path must NOT be protected
     (`ProtectedPathCache.IsProtected` false, with `Loaded()` true: an unloaded Deluge
     list means unknown, not free); if it is protected, it is an in-place import or
     under an import path or iTunes, and only the torrent removal may remove it.
   - In-place imports (`MarkImportedInPlace`): there is no library copy; the torrent
     removal is the only removal.
   - A file another live row still names stays (`PurgeKept`), with bytes reclaimed 0.
6. Finalise ledger entries (`reclaimed`, with bytes counted per 3.8a). A crash between 4
   and 6 leaves `pending` entries; the next run re-checks and finishes (purge treats an
   already-missing file as removed).
7. Dry run by default: the preview lists groups, books, torrents, files, refusals with
   reasons, and the bytes estimate. Apply is a separate explicit run.

Undo cannot bring back deleted bytes. After step 5 the only recovery is a re-download
(which `CheckFingerprint` would block: the run must say so, and the unblock path must
exist).

#### 3.8a Space accounting

- Reflinked files share blocks; nothing is freed until the last reference is gone, so
  bytes count only when BOTH the torrent data and the library copy of a file are gone.
- The code cannot tell today whether a library copy IS a clone: `ReflinkOrCopy` falls
  back to a full copy silently and nothing records which happened. Shared-extent
  detection (FIEMAP on Linux) does not exist. Until it does, the preview reports "up to
  N bytes", not a promise.
- On the production filesystem (ZFS per the project notes), snapshots keep deleted
  blocks until the snapshots that hold them are destroyed, so free space does not move
  after a reclaim until snapshot rotation. Block cloning support, and whether the
  library copies are clones at all, must be checked on the host (pool feature and the
  pool's clone-accounting properties) in phase 5. APFS and btrfs behave the same way
  for clones but have their own snapshot rules. All UNMEASURED.
- Measurement that can be checked: per-file logical sizes removed (exact), plus the
  pool's clone accounting before/after, plus free space after the next snapshot rotation.

### 3.9 What we keep about files that were reclaimed (recommendation)

Never keep the bytes, always keep the proof.

Finding from review: `PurgeVersion` ALREADY keeps the `book_file` rows (the version
ends `inactive_purged`), and `CheckFingerprint`'s re-download protection depends on those
rows. Moving rows into a ledger (the 1.2.0 proposal) would have broken re-download
protection unless `CheckFingerprint` learned the ledger, and needed an exception to the
never-delete-rows rule. Revised recommendation: NO exception. Rows stay, hidden by the
store-level filter from 3.5; the ledger is an additional, append-mostly record.

- **Entry:** book, old version, `superseded_by` (new version and file), library-relative
  path (no host paths), size, sha256, codec, duration, bitrate, fingerprint digest and
  store key, torrent hash and torrent-relative path, per-file score, minimum and tool
  versions, `superseded_at`, `reclaimed_at`, state (`pending` | `reclaimed` | `kept`),
  bytes counted. Format version from day one.
- **Keys:** `retired_file:<book_file_id>` (primary; sha256 is not unique, the same file
  can sit in two books), index `retired_file_sha:<sha256>:<book_file_id>`, index
  `retired_file_book:<book_id>:<book_file_id>`. Written in one Pebble batch with the
  state change they describe.
- **Summary counters** (count, bytes reclaimed, bytes held in retention): one key
  updated from many workers is a contention point; keep per-group deltas in the same
  batch as the entries and fold them in the op's final step, with a recompute command
  that rebuilds them from the entries.
- **Backup/restore/cutover:** the new prefixes go into the backup and cutover prefix
  checks in the same PR, with a round-trip test.
- **Retention:** keep indefinitely by default; `reclaim_ledger_retention_days` prunes it,
  and pruning is the only thing that makes the proof go away.

### 3.10 Failure cases the design must survive (test matrix)

| Case | Expected |
|---|---|
| Crash after build intent, before temp file complete | Recovery sweep deletes the temp file (scanner never saw it), intent marked failed. |
| Crash after rename into place, before `book_file` row | Recovery finds the intent, creates the row and continues, or removes the m4b if verification evidence is missing. |
| Crash mid-swap | `ResumeVersionSwap`. |
| Crash after supersede, before cleanup | Nothing to do; retention clock running. |
| Crash after ledger `pending`, after torrent removed, before library purge | Next run: torrent gone (`ErrTorrentNotFound` is success here), purges library copy, finalises. |
| m4b truncated but header says full length | Full-decode check fails (measured). |
| One wrong/duplicated/missing file in a 40-file book | Per-file minimum fails. |
| Retag of new m4b during retention | sha changed → re-fingerprint → pass. |
| Old file edited or retagged during retention | sha changed → group refused. |
| Library copy is a full copy, not a clone | Removed the same way; accounting counts both sides (when detectable). |
| Two books share a file | `PurgeKept`; ledger `kept`, 0 bytes. |
| Torrent holds audio never imported | Removal blocked, reported. |
| Torrent holds a sidecar only beyond the book's audio | Removal allowed. |
| Cleanup run twice / two runs at once | Group locks + idempotent states; second run finds nothing due. |
| Cleanup during scan, organise, dedup merge | Merge lock; purge refuses or waits. |
| Superseded version reached by the nightly trash sweep | Impossible: `superseded` is refused by every transition except the cleanup op's own (test it). |
| Crash after `superseded → trash`, before the purge | Next cleanup run resumes the purge. If it never runs, the 14-day trash clock purges it, acceptable because every gate already passed and the ledger is `pending`. |
| `Ratio` = -1 | Seed gate not met. |
| Old files under the iTunes tree | Purge guard keeps them; group reported as partial. |
| `malformed-m4b-transcode` picks up a superseded file | Must skip non-active versions (test it). |

## 4. Phases and exit criteria

0. Spike (read-only). Exit: a recorded provider choice; the response shape (fields for
   runtime, intro/outro, accuracy present or not); coverage over the 20-book sample;
   rate limits; measured ASIN coverage of the library; the distribution of
   |provider runtime − decoded duration| for the sample.
1. Fetch and store provider chapters with provenance and a raw-response cache; an op to
   fetch for one book or a filtered set; preview first. Exit: chapters stored for the
   sample; parser, cache and provenance tests green; a test proves embedded chapters are
   unchanged; the new prefix passes the backup and cutover prefix checks.
2. Validation (3.3). Exit: each sample book is accepted or refused with numbers and the
   alignment used; tolerance default chosen from the phase 0 distribution and written
   into this plan.
3. Build (3.4) and supersede (3.5) on the decode worker, behind a preview and a
   single-book apply, on the prod copy. Exit: one multi-file mp3 book and one single-file
   m4b book converted; ffprobe shows the provider chapters; ABS returns ONE file and the
   provider chapters for each (old tracks not listed); listening position in seconds
   unchanged in ABS for a test user; undo restores the old version as primary; the
   nightly trash cleanup run against the copy leaves the superseded version untouched;
   iTunes and library state flags unchanged after a full scan.
4. Fingerprint verification (3.6). Exit: per-file score distributions recorded for
   at least 20 real books (same, re-encoded) and the injected failures (truncated,
   swapped, duplicated file); the threshold chosen so every injected failure fails and
   every real build passes, and written into this plan.
5. Config (3.7) and the cleanup op (3.8), dry run only. Exit: preview on the prod copy
   lists groups, refusals and "up to" bytes; filesystem clone status of the library
   copies measured; owner reviews the list.
6. Controlled apply: 20-book sample, then batches, per the prod apply review gate. Exit:
   logical bytes removed equal the preview's file list; Deluge has no torrent the ledger
   says was removed and every other torrent untouched; ABS lists every sampled book with
   one file; free space checked after the next snapshot rotation and the difference
   explained (not required to equal the preview).

## 5. Tests

- Unit: chapter parser (provider fixtures with Batman comic titles only), validation
  edges (tolerance ±1 ms around the limit, each alignment, non-monotonic offsets, empty
  titles, sub-second chapters), ffmetadata generation, config defaults (everything off),
  connected-group partitioning, the `superseded → trash` transition refused for every
  caller except the cleanup op, torrent rule (all audio superseded, sidecar-only extra,
  unmapped audio), seed gate (including `Ratio` -1), retention comparison, ledger key
  and counter recompute.
- Mutation checks on the decisions that can lose data: the per-file MINIMUM (a mutant
  using the median must be killed by the duplicated-file fixture), the coverage ratio,
  the full-decode check, the torrent rule, the seed gate and the retention comparison.
- Integration: build an m4b from fixture audio and probe chapters back; the truncated,
  swapped and duplicated builds from Appendix A as fixtures (synthetic audio generated in
  the test, no recorded speech); fake Deluge server for removal; the 3.10 crash matrix;
  run the cleanup twice and concurrently (`-race`, real concurrent workers).
- Prod-copy rehearsal for phases 3 and 6 before any real run.

## 6. Rollback

Phases 1 to 5 add data and the superseded state; rollback is undo (swap the old version
back, drop the new one). After phase 6 the old files and torrent are gone and undo
cannot restore bytes, which is why it is opt-in, retention-delayed, fingerprint-gated,
dry run first, and sample first. The retention window is the rollback window.

## 7. Risks

- Wrong chapter set for an edition: validation and refusal (3.3).
- Re-encode quality or size surprises: no size win at equal bitrate (measured);
  configurable bitrate, never above source; size report in the preview.
- Disk headroom while both copies exist: the preview reports peak extra space; batches
  sized to free space.
- Deluge removal taking data another book needs: connected groups and the torrent rule.
- Reflink and snapshot accounting: 3.8a. Bytes freed can only be promised as "up to".
- Provider rate limits and ToS: spike measures them; cache raw responses.
- ABS listening positions: the m4b timeline equals the old one to 0.025 s (measured), so
  positions in seconds carry over; per-file ids change, so verify in phase 3.
- iTunes and ABS library state: the supersede must not flip them back (scanner state
  hazard notes); phase 3 exit checks it after a full scan.
- Decodes on the production server: forbidden; 3.0.

## 8. Owner rulings and open questions

Resolved (2026-12-01 02:01 EST):

1. Multi-book torrents: removed only after EVERY book in it has been processed
   (converted, supersede recorded, fingerprint verdict passed). See item 9 for what
   that means for audio in the torrent that is not in any book.
2. Seeding: removal waits for BOTH seed ratio and seed time, both configurable, 0
   ignores one.
3. Library reflink copy: cleanup removes the library's old copy as well as the torrent
   data; removing only one side frees no space. Note: in-place imports have no separate
   library copy (3.8 step 5).

Resolved (2026-12-01 13:50 EST):

4. Default retention when auto cleanup is on: 30 days (cleanup itself stays default off).
5. mp3 and other non-AAC sources: AAC at the source bitrate, capped at 96-128 kb/s, keep
   the source channel count, never above source.
6. A refused chapter set: build the single m4b anyway with one chapter per source file
   and raise a review item showing the rejected set. The book is never skipped.
7. Ledger and the never-delete-rows rule: no exception needed. Keep the rows (purge
   already does), hide them in the store read, and keep the ledger as an extra record
   (3.9).
9. Audio in a torrent that maps to no book: blocks removal of that torrent and raises a
   review item; non-audio sidecars are allowed.
10. A reclaimed release is blocked from re-download, with a one-click owner override.

Still open:

8. (before phase 3) Soft-delete state: new `superseded` status refused by every
   lifecycle transition (recommended), or `alt` plus a supersede record?

Owner direction (2026-12-03 21:35 EST), binding:

11. **Chapters for every single book, eventually.** Priority is single-file books that
    carry no chapter markers (today `loadChapters` synthesizes ONE chapter for the whole
    file, so the player shows a 10-hour "chapter"). See 8a.
12. **Transcript check at the boundaries.** Before a chapter set is accepted, transcribe a
    short window around each proposed boundary and confirm the narration lines up
    (a "Chapter N" / chapter-title announcement, or a clear section break) close to the
    proposed time. This replaces the silence-probe idea in 3.3 as the boundary check.

## 8a. Chapters for every book (owner 2026-12-03)

Goal: every book the ABS API serves has real chapters. The ABS clients (AudioBooth on
iOS, Lissen on Android) do not read markers from the file themselves; they show
`media.chapters` from our ABS item response, which `mapper.go` `loadChapters` fills from
`chapters:<bookID>` or synthesizes. So "ABS gets it right" means: get the right rows into
the chapter store (and, for files we write, into the m4b's chapter atoms too).
VERIFY in phase 0 that the item, play-session and `/api/items/:id/play` responses all
carry the stored set, not only the item response.

Source ladder (first one that passes validation wins; provenance recorded per 3.2):

1. `embedded`: markers already in the file (`chapters-backfill`). Still verified by the
   transcript check on a sample: rips with "Track 1..N" markers every 10 minutes are
   embedded but not chapters, and should fall through.
2. `provider:<name>`: Audnexus/Audible chapters by applied ASIN (3.1), aligned per 3.3,
   then transcript-checked.
3. `detected`: books with no ASIN or a refused provider set. Candidate boundaries from
   silence gaps (ffmpeg `silencedetect`), then a transcript window at each candidate;
   keep those where the narration announces a chapter/part/prologue/epilogue. Titles come
   from the announcement text ("Chapter Seven", or the spoken title).
4. `synthesized`: one per file (multi-file) — the current fallback, kept only when 1-3
   all fail, and listed in a review queue so it is visible, not silent.

Transcript check (rule 12):

- Window: about 20 s starting 5 s before each proposed boundary (tunable from the phase-0
  sample). Only the windows are decoded, never the whole book, so cost is roughly
  chapters × 20 s of audio per book.
- Pass: a chapter-announcement match (number words or digits, "part", "prologue",
  "epilogue", or a fuzzy match on the provider's chapter title) within ±N s of the
  boundary. Record per-boundary offset; if the provider set is consistently shifted by
  the same amount (intro stripped), apply that shift and record it, per 3.3.
- A set passes when ≥ X% of boundaries match (X from phase 0; X is 70% by default). A
  set that misses X is told apart by what the transcript shows, because "the narrator
  does not announce chapters" is not evidence against a set (books whose chapters are
  not announced, e.g. some non-fiction, need the silence evidence instead — record which):
  - `pass` / `shift_suggested`: at least X% of boundaries match (the shift is applied and
    recorded when the matched ones agree on one offset).
  - `fail`: the set misses X and is not merely unannounced: a chapter heading is heard
    away from every boundary, or no more than half the boundaries lack an announcement
    (the rest are announced wrongly or off by more than the tolerance). Failure is a refusal
    recorded with the per-boundary numbers, then the next rung.
  - `unannounced`: most boundaries (default more than 50%) have narration but no
    announcement, and no heading is heard anywhere else. The set is neither confirmed nor
    refuted; it falls to the silence evidence rather than being refused.
  - `incomplete`: the worker could not be asked or its answer cannot be used, including
    "no speech recognised at most boundaries" (default more than 50% silent), which is a
    worker that heard nothing, not a narrator that announced nothing. Never evidence
    about the chapters; asked again by a later run.
- Recall signal: every verdict also counts the chapter headings spoken in the windows
  that no boundary of the set reaches (`unmatched_headings`). A set can pass at 70% and
  still skip chapters; the count is what shows it, and it is recorded on passes too.
- Where it runs: transcription is a DECODE, so never on the production server. Use the
  Mac Metal Whisper worker (`docs/plans/2026-08-28-metal-whisper-worker.md`,
  `internal/transcribe/remote.go` protocol) or the niced whisper worker allowed on u0
  since 2026-11-16. Jobs queue durably and simply wait when no worker is up.

Order of work (each a PR, preview → 20-book sample → apply, per the prod apply rule):

- C0: measure. Count books by state: single-file/no-markers, single-file/with-markers,
  multi-file, with applied ASIN. Spot-check that AudioBooth shows a stored set.
- C1: chapter provenance field + `detected` source + review queue for `synthesized`.
- C2: transcript-window job on the whisper worker (window extract via ffmpeg on the
  worker, not prod) + boundary matcher with tests on Batman-titled synthetic audio.
- C3: provider fetch (3.1) feeding the same matcher.
  Built as `books.maintenance.chapters-provider` (2026-12-29). The best-fitting
  alignment is used, not the first within tolerance. With `detect` the same job runs
  rung 3 for the books no list fills: `silencedetect` runs on the worker over the whole
  file (10-minute probes), and the numbering the narrator speaks is the check. An
  unannounced list is accepted when 80% of its starts are at a pause.
- C4: backfill op over the library, single-file/no-markers first, `registry.RunItems`
  with an explicit `Concurrency` sized to the worker pool.
- C5: write accepted chapters into the m4b atoms when a file is next rewritten (3.4);
  never rewrite a file only to add chapters unless the owner opts in.

## 9. Sequencing

After the platform-core deploy, the ASIN and `auto_filled` backfills, and the metadata
apply, since phases 0 and 1 key off applied ASINs.

## Appendix A: measured results (2026-12-01)

Synthetic speech only (macOS text-to-speech, random sentences, no library files),
three parts of 56.90 s, 54.35 s and 54.37 s (165.63 s total), mono 44.1 kHz. Tools:
ffmpeg 9.1, fpcalc (Chromaprint) 1.6.2. Similarity numbers come from the repo's own
`WholeFileSimilarity` and `bestShiftSimilarity`, run in a throwaway test against
fpcalc raw prints, and agree with an independent port to three decimals.

Build:

| Check | Result |
|---|---|
| mp3 parts concat → AAC 64k m4b with ffmetadata chapters in one pass | Works; 3 chapters read back by ffprobe at exact ms boundaries; title/artist tags read back |
| Output duration vs input sum (3 files; 40 files; 3.5 h single file) | +0.027 s; +0.025 s; 0.000 s |
| AAC-in-m4a parts concat with `-c copy` | Works, chapters read back; "Non-monotonic DTS" logged at each of the 2 joins |
| m4b cut to 70% of its bytes (faststart) | ffprobe: full 165.66 s, 3 chapters (PASSES a header probe); full decode: stops at 114.77 s with decode errors |
| Size, 3.5 h: 64k mp3 → 64k AAC m4b | 100.2 MB → 102.3 MB (+2%) |

Fingerprint (reference = the lossless source concatenated):

| Pair | WholeFileSimilarity | bestShift (±5 s) |
|---|---|---|
| mp3 → AAC re-encode m4b | 0.968 | 0.968 |
| AAC parts copy-concat m4b | 0.931 | 0.931 |
| truncated m4b (70% of bytes) | 0.550 | 0.968 over 906/1316 frames |
| parts 2 and 3 swapped | 0.706 | 0.727 |
| part 2 replaced by part 1 again | 0.625 | 0.705 |
| same text, same voice, different pace (re-recording proxy) | 0.572 | 0.586 |
| unrelated text | 0.570 | 0.592 |

Per-file mapped comparison (each mp3 part vs its slice of the m4b, window pipeline,
±5 s shift; computed with the Python port of `bestShiftSimilarity`, which matched the Go
function on every whole-file pair above): clean re-encode min 0.965; copy-concat min 0.922; swapped min 0.605;
duplicated part min 0.601 but MEDIAN 0.963.

Cost on one Apple M1 Max, 10.1 h m4b: full decode 22 s; whole-file fpcalc 17 s; one
120 s window 0.17 s. Encode mp3 → AAC 64k mono: 113 s for 3.5 h (about 111x realtime,
about 330 s per 10 h).

UNMEASURED (needs phase 0/4/5 or the host): real narration and music beds; low-bitrate
and lossy-to-lossy sources; mp3s without gapless headers; provider chapter shapes,
intro/outro offsets and runtime differences; ZFS block cloning, snapshot effects, APFS
and btrfs accounting; Deluge `seeding_time` semantics across pause/resume; cost on the
decode workers actually used.

## Appendix B: changes in 1.3.0

Corrected anchors (ABS fallback line, chapter store path, transcode behaviour, version
API, fingerprint API, Deluge fields, config style); the old version no longer goes to a
state that the 14-day trash sweep purges; full-decode verification instead of a header
probe; fingerprint gate on the per-file minimum with a coverage check, measured
threshold; re-verify at cleanup by sha256; partition by connected torrent group;
torrent data removed only through Deluge; in-place imports; seed ratio -1; space
accounting promises "up to" and accounts for snapshots; `require_fingerprint_match`
removed; ledger no longer needs the row-deletion exception; decodes routed off the
production server; failure matrix and checkable exit criteria added.
