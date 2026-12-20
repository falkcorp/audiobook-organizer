<!-- file: docs/executive-summaries/2026-12-20-dupes-whole-book-executive-summary.md -->
<!-- guid: cbd49cfe-7bdd-476e-ba75-e0278561b5fa -->

# Duplicate review compares whole books

## Executive summary

- The duplicate list was mostly noise: about three in four pairs were chapters or tracks
  matched against each other, and almost half named a book that was already merged away.
- Chapters, tracks and books that are already merged or in the trash no longer get paired.
- "Exact" no longer shows as a 100% match. Each pair now says why it was matched, and the
  phone card warns when the two books have very different lengths.

## Why "exact 100%" was misleading

**What it was** — "The Long Way Home" showed as an exact, 100% duplicate between a 15-hour
copy and a 7.5-hour copy. "Exact" only meant "same author and same title"; nothing checked the
lengths, and every exact pair showed 100%.

**Why it mattered** — A reviewer picking which copy to keep trusted a label that never looked
at the audio. (That book's 15 hours was itself wrong: two copies of the same file were added
together.)

**What changed** — Matches on title, ISBN or metadata record are dropped when the lengths are
more than 20% apart, unless one is an exact multiple of the other, which points at a copy
counted twice; those stay, with the gap spelled out. The cards name the rule that matched.

## Why the list was mostly fragments

**What it was** — Of 17,649 waiting pairs, about 76% involved a chapter, track or stray copy
that had been imported as its own book. One 139-track book produced 8,770 pairs by itself.

**What changed** — Title-based matching now ignores anything under 30 minutes, titles with
different track or volume numbers, titles that are just the author's name, and titles that
differ by a whole word. Matches backed by real content (the same file, ISBN or metadata
record) still work for short items. Existing junk pairs are cleared by the stale-pair cleanup
job, which only changes a pair's status and can be undone.
