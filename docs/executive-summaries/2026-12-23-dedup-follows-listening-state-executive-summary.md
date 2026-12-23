<!-- file: docs/executive-summaries/2026-12-23-dedup-follows-listening-state-executive-summary.md -->
<!-- guid: 1098eaf5-284b-4028-9b4e-e7ae46b73141 -->

# Merging duplicate books no longer loses your place

## Executive summary

- When the duplicate-books cleanup folds two copies of a book into one, each listener's place
  in the copy that goes now moves to the copy that stays: where they were, whether they
  finished, and their bookmarks.
- A phone app that remembered the removed copy now opens the kept one instead of a missing
  book.
- The cleanup can now be undone, which brings the removed copy back with everything it had.

## Before

**What it was** — The cleanup moved a duplicate's audio files to the copy it kept and put the
duplicate in the trash. Everything about listening stayed on the duplicate.

**Why it mattered** — Emptying the trash then deleted that listening history for good, with no
warning. Listening apps that had the duplicate saved showed a book that no longer existed.
Nothing the cleanup did could be undone.

## What changed

- **Your place follows the book:** position, progress, finished state and bookmarks move to
  the kept copy before the duplicate is removed. When the duplicate is a single chapter of the
  kept book, the position lands at that chapter, and a finished chapter does not mark the whole
  book finished.
- **Nothing is removed that cannot be moved:** if someone's place cannot be moved, or it is
  not known where a listened chapter sits in the kept book, the duplicate is kept and the
  reason is logged.
- **Undo:** every step is recorded before it is made, so undoing the run puts the duplicate
  back with its files, its place and its app link. While an undo is still possible, the trash
  keeps these duplicates.
- **No collisions:** the cleanup no longer runs at the same moment as a book merge or undo on
  the same books.

## What an undo does not put back

- Details the cleanup copied onto the kept book (a missing year or narrator, tags) stay there.
- If the kept book was pulled into the duplicate's version group, it stays in that group.
- Apps that saved the position inside a particular audio file of the restored copy start that
  file fresh.
