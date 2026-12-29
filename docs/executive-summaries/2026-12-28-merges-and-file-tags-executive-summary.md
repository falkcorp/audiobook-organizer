<!-- file: docs/executive-summaries/2026-12-28-merges-and-file-tags-executive-summary.md -->
<!-- guid: 22dbc644-f9da-4b75-8520-a2ddf2cf41c1 -->

# Merges lose less, and more edits reach the files

## Executive summary

- Merging two copies of a book now fills every blank on the kept copy, and undoing an author merge
  brings back exactly the name the book showed before.
- Clearing a series number, a year or a genre now also changes the audio files.
- Nothing in the library was changed by this work. Books are updated as they are next merged,
  undone or edited.

## Merges

**What it was** — When two copies were merged, a detail that was blank on the kept copy was only
filled if it had never been set. One that had been emptied stayed blank although the other copy had
it. Undoing an author merge could show a slightly different author name than before. Library copies
made by background jobs had no chapters until a later repair.

**The fix** — Blanks are filled either way, unless the owner locked them blank. The undo records the
shown name and puts it back. Chapters go along with the copy.

## File tags

**What it was** — The audio files kept the old series number, year or genre after it was cleared in
the app, and emptying the Year box did nothing at all. Some undos fixed the app but left the undone
names in the files. For M4B files, the repairs could not see the artist and album stored in the app.

**The fix** — Those edits and undos now reach the files, and the repairs read M4B files like others.

## What was left

Renaming or merging an author, narrator or series still left the old name in the files. The
[background tag writer](2026-12-29-background-tag-writer-executive-summary.md) closes that gap.
