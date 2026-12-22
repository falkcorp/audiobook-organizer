<!-- file: docs/executive-summaries/2026-12-22-reconnect-books-to-files-executive-summary.md -->
<!-- guid: 8e41c6d7-2f9b-4c35-b05a-7a63d18e9f24 -->

# Books that lost track of their own audio

December 22, 2026

## Executive Summary

- About 7,000 books in the library had no working record of their audio file, although the audio was on disk.
- For about 4,000 of them, the file had been moved and the record still named the old place. Nearly all of those are single-file books.
- About 2,900 others appear to be second entries for audio another book already has. They need a different fix.
- A repair can now reconnect about 2,600 books safely. It has not been run on the library yet.
- The library scan can no longer leave a record behind when a file moves.

## Moved files left their records behind

**What it was** Until September, tidying a single-file book moved the file and updated the book, but not the separate record of the file. Later scans saw that a record existed and did not check that it was right.

**Why it mattered** These books could show no length or fail to play. Jobs that look for duplicates or empty books could treat them as having no audio.

**The fix** When a book has one record, that record is dead, and the audio sits exactly where the book says it is, the repair points the record there. It leaves the book alone when any other book has a record of the same file.

## Books that jumped between two copies

**What it was** Every tidied file carries the id of its book. When two copies of a file existed, each scan moved the book to whichever copy it read last. One book was moved almost 6,000 times.

**The fix** A book now moves only when its old file is really gone. A second copy is listed as skipped.
