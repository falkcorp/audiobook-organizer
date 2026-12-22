<!-- file: docs/executive-summaries/2026-12-22-m4b-conversion-keeps-files-executive-summary.md -->
<!-- guid: ba58635b-a9b9-4928-8851-b8e555698600 -->

# Converting a book to M4B never overwrites another file

## Executive summary

- Converting a book to M4B can no longer replace audio that is already there.
- Converting a book that is already an M4B now keeps the original next to the new copy.

## What it was

The converted book was saved in the book's folder under the book's name. If a file with that
name was already there, such as another edition of the same book, it was replaced without a
warning. A book that was already an M4B replaced its own original, even when the original was
supposed to be kept.

## Why it mattered

The replaced audio was gone, and nothing in the app said so. The other book still showed in
the library but would have played the wrong recording.

## What changed

The conversion never replaces a file. If the name is taken, the new file is saved beside it
with "_copy1" added to its name. This does not bring back audio that was replaced in the past;
that has to come from a backup.
