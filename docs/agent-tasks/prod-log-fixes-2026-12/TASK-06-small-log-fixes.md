<!-- file: docs/agent-tasks/prod-log-fixes-2026-12/TASK-06-small-log-fixes.md -->
<!-- guid: a0de6443-830b-4c4e-8b88-232e778545ba -->

# TASK-06: Small log and error-status fixes from the 2026-12-16 inventory

**TODO id:** `PROD-LOG-SMALL-FIXES` · **Priority:** P2 · **Effort:** S

## Start here

```bash
REPO=/path/to/audiobook-organizer   # your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/prodlog-task-06-small-log-fixes" -b agent/prodlog-task-06-small-log-fixes origin/main
cd "$REPO/.worktrees/prodlog-task-06-small-log-fixes"
```

Read `CLAUDE.md` first (worktree discipline, file headers are `file` + `guid`
only, changelog and TODO go through `changelog.d/` and `todo.d/` fragments, the
concurrency rule). Re-verify every file and line named below with `grep`
before editing: line numbers drift. Prod evidence comes from the 2026-12-16 log
inventory (journal 2026-12-02 to 2026-12-16, 5.9M lines): the summary is
[`INVENTORY.md`](INVENTORY.md) in this folder, the full
per-group file is kept outside the repo by the owner
(not public).

Do not deploy. Open a PR (draft is fine), add a `changelog.d/` fragment, and
check off the matching `TODO.md` entry (grep `TODO.md` for the TODO id below; if
the `todo.d/` fragment has not been assembled yet, delete it in your PR).

## Problem

A bundle of small, independent fixes. Each is one commit.

## Steps

1. **Version on start.** The binary never logs its version at start, so 41 of
   43 restarts in the journal can't be tied to a version. Log one INFO line at
   boot with version, commit, build date and the release track.
2. **Metadata review list 500 on client cancel.** When a browser drops its
   request to the metadata review list, the server logs a 500 instead of a
   client cancel (seen on the R4 deploy, 2026-12-16). Map a canceled request
   context to 499/no-error-log, as the other handlers do (grep `isRequestGone`).
   The same deploy flagged the review query as slow: measure it.
3. **Canceled scan logged as ERROR.** `library scan failed: scan canceled:
   context canceled` (29 times, twice on 12-16). A cancel (by a person or a
   shutdown) is not a failure: INFO with who canceled.
4. **identity_stale gate blocks** (most of v0.235.0's first 124 non-INFO lines)
   and the **author-books-index reconcile failure** at boot: read them on prod,
   decide whether they are expected after the R4 migration (then INFO and
   once) or bugs (then fix).

## Done when

- One PR, a test per item where there is behaviour.

## Step 4 findings (production journal, 2026-12-19)

Read by Claude from the production journal, read-only. The R4 boot is process start
2026-12-16 17:03:20Z. Its first 200 non-INFO lines: 99 `not applied:` gate refusals, 48
metadata extraction WARNs, 10 config overrides, 1 `author-books-index: reconcile failed`
(plus its `complete:` WARN), and others.

### identity_stale: not a boot event, and not caused by R4

- All 581 WARN lines naming `identity_stale` since 12-02 come from
  `books.metadata.batch-apply-cached` runs (owner-started bulk applies), one line per
  refused book, written by `batchApplyRefusedLine` (`internal/server/batch_apply_log.go:120`)
  from `internal/server/batch_apply_op.go:709`. Level WARN in the run's own log is as
  designed; this is not a boot-once message.
- By run: `01M9YQAMTAR19GXQJ3EBEWBZGS` 29 and `01M9YQAVAZVSFZEG9Y0H6WT3K3` 111 (12-16
  06:xxZ), `01M9ZWDAQVQE8NP72BDDDRY18Q` 91 (12-16 16:54Z, v0.234.1, before R4),
  `01M9ZX56NJHPJ5AJCVZE5KG2W9` 91 (12-16 17:07Z, just after the R4 boot: these are "most of
  the first 124 non-INFO lines"), `01MA076A4XHHYFFVQQ4TJG87VQ` 183 (12-16 20:02Z),
  `01MA3JYEEH7G2Q273RH7G9WGP8` 56 and `01MA3JYGQF340QX2HF2Y82M00Q` 18 (12-18 03:26Z), and 2
  single lines. By day: 12-02..12-15 0, 12-16 507, 12-17 0, 12-18 75, 12-19 0.
- All are `metadata cache stale: source hash mismatch`; 415 of the 441 lines from 12-16
  14:00Z on add "the candidate … does not match the transcription … it was found by".
  Sample: `not applied: "Battle Mage Farmer [05] Transformation" → "Transformation" by
  "Seth Ring" (Audible, score 7.01) — gate_blocked; gate: identity_stale (metadata cache
  stale: source hash mismatch: book 01KNDBY07F46804F81FRP83QZ0 …; the candidate
  "Transformation" does not match the transcription "Battlemage Farmer Book 5
  Transformation" …)`.
- **Classification: a gate bug that is only partly fixed.** The same 91 books were refused
  on v0.234.1 minutes before R4. `internal/server/batch_apply_one.go:564-573` documents this
  case (owner-reviewed row fetched by the transcribed title, whose transcription puts the
  series around the title). That fix (`80f209b52`) was in v0.235.15, yet the 12-18 runs on
  v0.235.15 still refused 74 books as identity_stale (71 with the transcription clause).
  The remaining cases need a code look; the book ids are in the run logs above.

### Why the 74 picks were still refused on v0.235.15 (2026-12-19)

Read from the two 12-18 runs (`01MA3JYEEH7G2Q273RH7G9WGP8`, `01MA3JYGQF340QX2HF2Y82M00Q`,
74 WARN lines). The lift in `planCachedApply` (`internal/server/batch_apply_one.go`,
`reviewedTranscriptExplains`) needs both `util.TitleAgreesWithSeries` and
`util.AuthorAgrees`. Of the 71 lines with the transcription clause:

- **44 fail on the author.** The transcription mishears the name: "Jerry Hill" for Gerri
  Hill, "Kirill Glavansky" for Kirill Klevanski, "Aaron Dempski-Bauden" for Aaron
  Dembski-Bowden, "Rick Brown narated by Jeffrey Cafer" for Ryk Brown, a Japanese
  candidate author against the heard romanized name. `AuthorAgrees` wants an equal surname.
- **The title fails when the intro adds anything that is not series + volume:** a
  publisher intro ("Penguin Random House Audio Presents. Rabbits", "Podium audio presents,
  Apothecary"), a tagline ("Silent Sun, hard science fiction", "Easter Core, a holiday
  dungeon core novella"), a subtitle ("The Playbook. Suit Up, Score Chicks, Be Awesome"),
  a roman numeral ("Dragonheart XIX"), or a candidate title with a decoration the
  transcription lacks ("Empire: The Empire Duet, Part 1", "(2nd Edition)",
  "[Dramatized Adaptation]").
- 3 lines have no transcription clause (plain source-hash mismatch): books
  `01KNDBYAXMYT23M76XC40TFV1J`, `01M106PTZWNFG368YERK983CAK`, `01KZRAEY3XEG4VHX2YWYMRWXXF`.

Every one of the 71 is the right book by eye. A trial rule, run offline over the 71, lifts
64: the candidate title with any `[...]`, `(...)` and text after `:` removed appears as a
contiguous token run in the transcription, and some candidate author's surname is at
least 0.6 similar (difflib ratio) to a heard token. The 7 it misses are a non-Latin
author (2), a heard surname too far off ("Quarry"/Corey, "Cordren"/Cawdron, "Roos"/Rus,
"Erky Gere"/Aer-ki Jyr), and one candidate title with extra words ("Midnight Bounties,
Buch 1 (German Edition)").

**Fix (Opus, owner-reviewed path only):** loosen `reviewedTranscriptExplains` along those
lines, for an owner-reviewed row pin only. Unattended and bulk paths keep
`MainTranscriptionMatch`. Watch the risk: a short candidate title ("Drive", "Valor") is
found inside many transcriptions, so keep `ts.ExplainsStaleIdentity` and every other gate
leg. The owner still saw this exact candidate on its row. Test with the 71 pairs above
(titles and authors only, no paths).

### Superseded: the owner-reviewed lift no longer needs the transcript to agree (2026-12-20)

Do not build the Opus fix above. PR #5475 (`09058f0`, re-landed in `4fa7573`,
first in v0.235.41) changed `planCachedApply` so that a hash-checked owner-review
pin (row or `review_bulk`, never the hashless marker) lifts `identity_stale`
whenever `ts.ExplainsStaleIdentity` holds, whether or not the transcription
agrees with the candidate. `reviewedTranscriptExplains` now only words the
detail line. Every one of the 71 transcription lines above meets that rule, so
the loosened title/author check would decide nothing.

Adversarial notes on the superseded spec and the current rule:

- The spec's loose check (contiguous title tokens, surname ratio 0.6) is weak
  on short titles ("Drive", "Valor"), so it was never a good sole proof. The
  current rule leans on the owner's review instead, plus every other gate leg
  (partial_book, asin_conflict, owner rejections, manual-only books), and
  `CandidateIdentityStale` still clears the lift when the book's ASIN changed
  after the fetch.
- A `review_bulk` pin lifts too, not only a single row. That is the owner's
  2026-12-20 ruling ("I told it to apply the metadata"); the bulk pin is still
  hash-checked, so it only applies a candidate the review page showed.
- The hashless bulk marker does not lift it: nobody saw a candidate.
- Still open: the 3 lines with no transcription clause (plain source-hash
  mismatch, books listed above) have `ExplainsStaleIdentity` false and stay
  refused. A refetch for those books gives them a fresh row.
- To land the 74, the owner re-applies them from the review page on a build
  with #5475. Prod deploys were stuck from 2026-12-18, so check the running
  version first.

### author-books-index reconcile failure: a real data gap, not R4

- Fires on **every** boot, before and after R4: 1 per boot, 8 boots since 12-16. Written at
  `internal/server/server_lifecycle.go:3297` (`runAuthorBooksIndexBoot`), after the summary
  at `internal/books/store/pebble_store_author_books_index.go:606`.
- Error: `author-books index not trusted: N listable book(s) carry an AuthorID their credit
  row does not name … maintenance.credits-backfill writes the missing credits`.
  `written=0`, `trusted=false` every time.
- N per boot: 17,394 (12-16 14:28, v0.234.1), 17,394 (R4), 17,348, 16,627, 16,606, 16,606,
  16,731 (12-18 02:03), 16,692 (12-18 03:57, current).
- `maintenance.credits-backfill` has not run since 12-16. The index stays untrusted (author
  book lists keep the slow scan) for the life of every process.
- **Classification: not once-and-INFO.** The fix is to run (or schedule) the credits
  backfill for ~16.7k books, or have the reconcile repair what it can. Running the backfill
  on production is the owner's call.
