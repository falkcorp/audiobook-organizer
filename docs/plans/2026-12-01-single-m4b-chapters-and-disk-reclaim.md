<!-- file: docs/plans/2026-12-01-single-m4b-chapters-and-disk-reclaim.md -->
<!-- version: 1.2.0 -->
<!-- guid: 6c1f0b52-7d3a-4e8b-9a14-3f5e2b8d7c60 -->
<!-- last-edited: 2026-12-01 -->

# Real chapters, one clean m4b per book, and opt-in disk reclaim

Status: PLAN ONLY. Nothing here is built. Owner rulings of 2026-12-01 are binding;
the open questions at the end need an answer before phase 5.

## 1. Goal

1. Every book has real chapter names and times, not one chapter per file or one
   chapter spanning a whole container.
2. A multi-file book (mp3 set, multi-file m4b) is converted to ONE new single m4b that
   carries the chapters and the applied metadata. The old version is moved to a
   soft-deleted state, never hard-deleted at conversion time.
3. Disk use shrinks: an opt-in, user-configurable cleanup removes the superseded
   copies and their torrent after a retention period, only when an audio fingerprint
   proves the new m4b is the same recording as the old files.

## 2. What exists today (verified 2026-12-01 against main `6185c78fa`)

| Area | Anchor | State |
|---|---|---|
| Provider fetch | `internal/metadata/audible.go` (`audibleProduct`, catalog `products` endpoint) | Reads title, authors, narrators, series, runtime, rating, categories. NO chapter field. Not fetched anywhere. |
| Chapter storage | `scanner.PersistChaptersForBook` (`internal/scanner/process_file.go`), `database.SaveChaptersForBook`, `GetChaptersForBook` | Stores chapters probed from the file's own embedded markers. Only on new/changed files; `maintenance.chapters-backfill` (`internal/plugins/maintenance/chapters_backfill.go`) probes the rest. |
| Read fallback | `handlers/abs/mapper.go` (~:243), `audioutil.SynthesizeChapters` | With no stored chapters, ABS gets one per file or one for the whole container. |
| Merge to m4b | `internal/transcode/transcode.go`: `Transcode` (:185), `BuildChapterMetadata` (:133), `CollectInputFiles` (:64), `BuildConcatFile` (:100) | Concats files via ffmpeg and writes generic "Chapter N" names from per-file durations. No provider chapters. |
| Version handling | `internal/versions` (ingest, swap, kept-sweep), `internal/undo` | Versions of a book, swap, and an undo journal exist. |
| Fingerprints | `internal/acoustid`, `internal/fingerprint` (whole-file, window LSH) | Chromaprint-style fingerprinting and similarity exist. |
| Deluge | `internal/deluge`: `Client.RemoveTorrent(hash, removeData)` (`client.go:483`), `ProtectedPathCache` (`protected_paths.go`), `integration.go` | Can remove a torrent with data. A protected-path cache already blocks deleting files a torrent still serves. Reuse, do not bypass. |
| Repo rules | CLAUDE.md / memory | NEVER delete `book_file` rows (repoint them). Do not free disk by deleting files unless the owner opted in. Prod applies go through the preview, 20-book sample, then apply gate. |

## 3. Design

### 3.1 Chapter source (phase 0 decides)

Candidates: Audnexus `/books/{asin}/chapters`, or Audible's own chapter data. Neither
is called today. The response shapes are UNVERIFIED; phase 0 is a spike that fetches
about 20 known ASINs from each, records the shape, coverage and rate limits, and picks
one (or Audnexus first, Audible second). Chapters are keyed by ASIN, so books without
an applied ASIN are out of scope until the ASIN backfills (and #5143's file/folder
ASIN extraction) have run.

### 3.2 Storage

Add a provenance to stored chapters (`source`: `embedded` | `provider:<name>` |
`synthesized`, plus the ASIN and the fetch time). Provider chapters are stored on the
book, never overwrite `embedded` ones silently: the build step chooses the set, and the
choice is recorded. Cache the raw provider response (as the metadata cache does) so a
re-run does not re-fetch.

### 3.3 Validation before use

A provider chapter set is used only when: the summed length is within a tolerance of
the file set's duration (configurable, default a few seconds per hour); the chapter
count is at least 1 and not absurd; titles are non-empty; offsets are strictly
increasing. Audible editions differ (intros, abridged cuts, retail vs library cut), so a
mismatch is a REFUSAL recorded per book, never a best-effort apply. Optional second
check: align the first chapter boundary against a speech/silence probe.

### 3.4 Build the single m4b

Extend `internal/transcode` (do not fork it):

- Input: the book's active `book_file` set in order, plus the chosen chapter list.
- Output: one `.m4b` with AAC audio, the chapter list (ffmetadata `[CHAPTER]` blocks
  built from the validated chapters, offset from t=0 of the concatenation), cover art,
  and the applied tags (title, author, narrator, series, ASIN, year).
- Single-file m4b/m4a books that already have the right audio only need the chapters
  (and tags) embedded: stream copy, no re-encode.
- Multi-file books are re-muxed or re-encoded; decide copy vs re-encode per source
  codec in phase 3 (mp3 to AAC needs a re-encode, AAC-in-m4a files can usually be
  concatenated with `-c copy`). Re-encode setting configurable (bitrate, default
  matches the source or 64k mono for speech).
- Write to a temp path on the same filesystem, probe the result (duration within
  tolerance of the inputs, chapter count equals the list), then move into place.
- Register the m4b as a NEW book version through `internal/versions` (ingest) so the
  existing version, swap and undo machinery applies; the new version becomes the
  primary only after the probe passes.

### 3.5 Soft-delete the old version

The old version is marked superseded and hidden from the library and ABS, files stay on
disk, `book_file` rows are repointed or kept per the existing rule (never deleted), the
action is in the undo journal, and a `superseded_at` and `superseded_by` are recorded.
This is the state the retention clock starts from.

### 3.6 Fingerprint verification (gate for any removal)

Compare an audio fingerprint of the new m4b with the fingerprints of the old files in
order (concatenated, or per-file windows mapped onto the m4b timeline). The check must
tolerate re-encoding (mp3 to AAC) and file boundaries: use the similarity measure in
`internal/fingerprint`, with a threshold chosen in phase 4 from real pairs (known-same
and known-different books, including a different edition by the same narrator). Record
the score and verdict on the supersede record. A fail, or a missing fingerprint, blocks
cleanup and raises a review item. A fingerprint match means the same recording; it does
not prove the chapters are right, which is why 3.3 exists.

### 3.7 Configuration (all default OFF)

- `reclaim.auto_cleanup_enabled` (bool).
- `reclaim.retention_days` (int; days after `superseded_at` before cleanup).
- `reclaim.require_fingerprint_match` (bool, default on, cannot be turned off while
  auto cleanup is on without an explicit second setting).
- `reclaim.remove_torrents` (bool) and `reclaim.min_seed_ratio` / `reclaim.min_seed_days`
  (honour Deluge seed rules before removal; see open questions).
- `chapters.fetch_provider` (name), `chapters.duration_tolerance`.
Settings go through the existing config layer so they appear in the settings UI.

### 3.8 The cleanup op

A maintenance op (registered like its siblings, with the fan-out concurrency the repo
requires: a bounded worker pool over the superseded set, one book per worker, so two
workers never touch the same book) that, per superseded book past retention:

1. Re-checks the fingerprint verdict and that the new version is still primary and its
   files still exist and probe cleanly.
2. Resolves the torrent(s): book files to torrent hash through the Deluge integration
   data. Remove a torrent only when EVERY file in it belongs to a superseded version
   (a multi-book torrent stays until every book in it is processed). Honour
   `ProtectedPathCache`; if a path is still protected, skip and report.
3. Waits until the torrent's seed ratio AND seed time both meet the configured
   minimums, and every book in the torrent is processed. Then calls
   `RemoveTorrent(hash, removeData=true)`.
3b. Removes the old reflinked copy in the library (the superseded version's files).
   Order matters for the space accounting, not for safety: the new m4b is already
   verified, so either side can go first, but the preview must report bytes freed
   only when BOTH the torrent data and the library copy are removed, since shared
   blocks free nothing until the last reference goes. Detect the shared-block case
   (same file cloned) so the report does not double-count or promise space that
   a surviving reference keeps. If the library copy is NOT a clone of the torrent
   data (a full copy), each side is counted separately.
3c. Deletes any remaining old files not covered by the above, recording each removal
   in the undo journal where reversible and in an audit record where not.
4. Dry-run by default (a preview report listing books, bytes reclaimed, torrents and
   files); apply is a separate, explicit run.

### 3.9 What we keep about files that were reclaimed (recommendation)

Yes, keep the record. Never keep the bytes, always keep the proof. Recommendation: a
separate **retired-file ledger**, not rows left in the hot file table.

- **What an entry holds:** book and version it belonged to, `superseded_by` (the new
  m4b's book/version and file), the file's library-relative path (no host paths), size,
  sha256, codec, duration, bitrate, the audio fingerprint (or a stable digest of it plus
  the fingerprint store key), the torrent hash and torrent-relative path, the fingerprint
  verdict and score that authorised removal, `superseded_at`, `reclaimed_at`, and bytes
  actually reclaimed (0 for the side that shared blocks).
- **Why a separate keyspace and not `book_file` rows:** `book_file` is read by the
  scanner, dedup, organise, the ABS mapper and the library listing. Thousands of dead
  rows would slow every one of those scans and force every reader to learn a "reclaimed"
  filter, and a reader that forgets the filter would show or re-import a file that no
  longer exists. A ledger keyed by sha256 and by book is written once, read rarely, and
  invisible to the hot paths. (Same Pebble store, its own key prefix, so it is covered by
  the existing backup, restore and cutover machinery rather than a second database.)
- **What it buys:** (a) the owner can see space at a glance: a summary row (count,
  bytes reclaimed, bytes still held in the soft-deleted retention window, bytes saved by
  reflink sharing) maintained as counters, so the UI and an API read it in O(1) instead
  of summing the ledger; (b) re-download protection: when Deluge or an import sees a
  torrent or file whose sha256 or torrent hash is in the ledger, it is recognised as
  already replaced and is not re-imported as a new book; (c) the audit trail that the
  removal was verified.
- **Retention:** the ledger is small (a few hundred bytes per file). Keep it
  indefinitely by default; an optional `reclaim.ledger_retention_days` prunes it, and
  pruning is the only thing that makes the proof go away.
- **The repo rule it touches:** the standing rule is NEVER delete `book_file` rows,
  repoint them. During the soft-delete window the rows stay exactly as they are. At
  cleanup, each row becomes a ledger entry and the row leaves `book_file` in ONE
  transaction (write ledger entry, then remove the row, never the reverse; a crash
  leaves both, which is safe and re-runnable). That is a deliberate use of "repoint": the
  identity moves to the ledger. It needs an explicit owner exception to the rule; the
  alternative that needs no exception is to keep the rows with a `reclaimed` state and
  filter them in every reader, which this plan advises against for the reasons above.
- **Migration/versioning:** the ledger is a new record type, so it carries a format
  version from day one and is added to the backup/restore and cutover checks.

## 4. Phases and exit criteria

0. Spike (read-only): provider chapter source, shape, coverage over a 20-book sample,
   rate limits, ASIN coverage in the library. Exit: a recorded decision and the
   measured ASIN coverage.
1. Fetch and store provider chapters with provenance and a raw-response cache; an op
   to fetch for a given book or a filtered set; preview first. Exit: stored chapters
   for the sample, tests for the parser, cache and provenance, no change to embedded
   chapters.
2. Validation (3.3) with per-book refusal records and a review list. Exit: sample
   shows accepted and refused sets with reasons.
3. The single-m4b build (3.4) and supersede (3.5) behind a preview and a single-book
   apply. Exit: one multi-file book and one single-file book converted on the prod
   copy, ABS shows real chapters, undo restores the old version.
4. Fingerprint verification (3.6) with a threshold set from real pairs. Exit: recorded
   scores for same, re-encoded and different-edition pairs, threshold justified.
5. Config (3.7) and the cleanup op (3.8), dry-run only first. Exit: preview report on
   the prod copy; owner reviews the list.
6. Controlled apply: 20-book sample, then the batch, per the prod apply review gate.
   Exit: disk reclaimed matches the preview, Deluge state matches, nothing missing from
   ABS.

## 5. Tests

- Unit: chapter parser (provider fixtures with Batman-comic titles only), validation
  boundaries (duration tolerance edges, non-monotonic offsets, empty titles), ffmetadata
  generation, config defaults (everything off), torrent resolution (all-superseded vs
  partial), retention clock.
- Mutation checks on the three decisions that can lose data: the fingerprint verdict
  gate, the all-files-superseded torrent rule, and the retention comparison; a mutant
  of each must be killed.
- Integration: build an m4b from fixture mp3s and probe chapters back; fake Deluge
  server for removal; crash-matrix style interruption between build, supersede and
  cleanup; run the cleanup twice (idempotent).
- Prod-copy rehearsal for phases 3 and 6 before any real run.

## 6. Rollback

Phases 1 to 5 add data and a soft-deleted state, so rollback is: restore the old
version through the undo journal, drop the new version. After phase 6 the old files and
torrent are gone, which is why it is opt-in, retention-delayed, fingerprint-gated, dry
run first, and sample first. The retention window is the rollback window.

## 7. Risks

- Wrong chapter set for an edition: mitigated by duration validation and refusal.
- Re-encode quality or size surprises: configurable bitrate, probe and size report in
  the preview.
- Disk headroom while both copies exist: the preview reports peak extra space; run in
  batches sized to free space.
- Deluge removal taking data a different book still needs: the every-book-processed
  rule and the protected-path check.
- Reflink accounting: removing only the torrent or only the library copy frees no
  space; the preview and the real reclaimed bytes must be measured on both sides
  (compare filesystem free space before and after the 20-book sample).
- Provider rate limits and ToS: spike measures them; cache raw responses.
- iTunes and ABS library state: the supersede must not flip them back (see the scanner
  state hazard notes); verify in the phase 3 rehearsal.

## 8. Owner rulings on the open questions (2026-12-01 02:01 EST) and what is still open

Resolved:

1. Multi-book torrents: a torrent is removed only after EVERY book in it has been
   processed (converted, supersede recorded, fingerprint verdict passed). Until then
   the torrent stays.
2. Seeding: removal waits for BOTH the seed ratio and the seed time. Both are
   configurable (`reclaim.min_seed_ratio`, `reclaim.min_seed_days`, either can be set
   to 0 to ignore it).
3. Library reflink copy: by default each book already has a reflinked copy in the
   library (a copy-on-write clone of the torrent's files). Cleanup must therefore
   remove the library's old reflinked copy as well as the torrent data. Removing only
   one side frees NO space, because reflinked files share blocks: the blocks are
   released only when the last reference is gone. See 3.8 step 3b.

Still open (need an answer before phase 5; item 7 before phase 3):

4. Default retention days when auto cleanup is turned on.
5. Re-encode target for mp3 sources (bitrate, mono or keep stereo).
6. Should a refused chapter set still allow the single-m4b build with embedded or
   synthesized chapters, or skip the book?
7. Approve the retired-file ledger (3.9) as an exception to the never-delete-
   `book_file`-rows rule, rows moving to the ledger at cleanup in one transaction?

## 9. Sequencing

After the platform-core deploy, the ASIN and `auto_filled` backfills, and the metadata
apply, since phases 0 and 1 key off applied ASINs.
