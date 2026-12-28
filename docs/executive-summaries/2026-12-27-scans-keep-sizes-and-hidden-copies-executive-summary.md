<!-- file: docs/executive-summaries/2026-12-27-scans-keep-sizes-and-hidden-copies-executive-summary.md -->
<!-- guid: 028d39c0-cc98-4ef7-bd85-9edc21703b82 -->

# Scans keep book sizes right and leave hidden copies alone

## Executive summary

- A library scan could replace a book's size with a few bytes. It no longer does.
- When a visible book and a hidden copy share a place on disk, scans now work with the visible
  book. New files go to it, not to the hidden copy.
- Copies that were merged into another book are left alone, like books in the trash.
- A book can no longer get two library copies from one run.
- A scan no longer replaces a narrator, publisher, language or Audible number that a book already
  has. It only fills in missing ones, so corrections stay.
- A scan no longer takes a very short book out of Audiobookshelf. Hiding a book is for a person to
  decide.
- A scan no longer reads thousands of unchanged folders again every time. It remembers which files it
  left alone and why, and looks again as soon as something about them changes.
- The faults were found in tests on a copy of the library's records, with automatic scans
  switched off.

## Before

**What it was**: Some books are stored as a folder. When a scan read such a folder as one item,
it saved the size of the folder's listing as the size of the book. A scan also asked for the
book at a path and could get a hidden copy as the answer.

**Why it mattered**: Wrong sizes make a book look broken in lists and checks. A new chapter
could have been added to a copy that nobody sees.

## What changed

The size and length of a book now come only from its own files. This also holds when a book's
stored path names another book's file, which a rehearsal on a copy of the library showed. The app
prefers the visible book when several share a path. Each book is copied into the library once, even when two parts of a
scan ask for it at the same time.

The rehearsal also showed that a second scan took as long as the first. Two in five files on disk are
copies or belong to books in the trash. The scan leaves them alone, but kept no note of that, so it
read them again each time. It now keeps such a note for each folder. When a file is added, or the book
that was the reason is trashed, restored or changed, the folder is read again. When in doubt, the scan
reads.
