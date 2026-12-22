<!-- file: docs/executive-summaries/2026-12-22-undo-metadata-merges-executive-summary.md -->
<!-- guid: d8040f2b-45ea-43c1-b2d9-42725218ba19 -->

# Merging two copies of a book can now be undone

## Executive summary

- When new details show that two books are the same book, the app folds one copy into the
  other. Undo now separates them again. Before, it could not.
- The copy that stays now picks up any details it was missing from the copy folded into it.
- Merges made before this change are not touched, and this undo does not work on them.

## Before

**What it was** — Applying details to a book could fold it into another copy, and nothing was
written down about it. Pressing Undo put the old details back but left the book hidden. The
copy that stayed was chosen by its audio files, so it was sometimes the one with a missing
description, narrator or series.

**Why it mattered** — A wrong merge hid a book with no simple way to get it back, and a
right one could throw away the better details.

## What changed

Every merge is now written to the history of each book it touches, and undoing it from any of
them puts them all back. If the app cannot write that history, it does not merge. The copy
with the better audio still stays. Its gaps are filled from the other copy, but details it
already has, and any you locked, are never replaced.
