<!-- file: docs/executive-summaries/2026-12-22-author-records-that-disagree-executive-summary.md -->
<!-- guid: 05f4d513-466d-49c5-b359-bf63da6d8448 -->

# Repairing books whose author records disagree

December 22, 2026 · [Author index tasks](../agent-tasks/author-index/README.md) · Tools ready; the library-wide run has not happened yet

## Executive Summary

- About 3,900 books store their author in several places that do not agree.
- Until they do, author pages load the slow way after every restart.
- Three repairs now decide the right author from evidence instead of guessing.
- A book with no evidence is listed with the reason and left alone.
- Every repair can be undone exactly.

## Names that hold several people

**What it was** Some author records hold two or more names, such as a pair of co-writers. The existing repair refused to split one when it could not tell where one name ended.

**Why it mattered** Those books did not show under either writer.

**The fix** When the metadata already applied to the book lists the writers one by one, the repair uses that list.

## Two answers to "who wrote this?"

**What it was** A book could name one main author, credit another one first, and display a third.

**Why it mattered** Different screens showed different authors, and nothing chose between them.

**The fix** A new repair picks the author the applied Audible metadata lists, then the author named inside the audio files. Two different people with the same name are never confused: those books are held for a person to decide.

## Authors that no longer exist

**What it was** Deleting or merging an author could leave books pointing at a record that was gone. The old repair gave such a book to the next name on its credit list.

**Why it mattered** The next name is often a co-writer, so the book could end up under the wrong author.

**The fix** The repair follows merges, uses the same evidence as above, and uses "Unknown Author" only when nothing names anybody.
