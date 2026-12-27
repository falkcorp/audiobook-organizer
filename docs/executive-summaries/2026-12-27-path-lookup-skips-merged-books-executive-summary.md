<!-- file: docs/executive-summaries/2026-12-27-path-lookup-skips-merged-books-executive-summary.md -->
<!-- guid: c78c2490-b166-4c2a-bc1c-e828039144a3 -->

# Scans find the current book, not an old merged copy

## Executive summary

- When the app looks up which book a file belongs to, it now picks the book in use, not a
  copy that was merged away or put in the trash.
- Nine books are known to have been affected. No book data was changed by the fault that we
  know of.
- Nothing has to be rebuilt. The fix works on the existing library as soon as it is running.

## Before

**What it was**: Each file path remembered one book. A copy that had been merged into another
book could keep that place, so a book later pointed at the same file was passed over.

**Why it mattered**: A library scan or import that asked "whose file is this?" could update
the old, hidden copy, or treat the file as new and add the book a second time.

## What changed

The app now checks whether the remembered book is still in use. If it isn't, or if no book is
remembered, it looks for another book at the same path before it answers. When only an old
copy is there, that copy is still found, as before.
