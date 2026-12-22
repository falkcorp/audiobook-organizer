<!-- file: docs/executive-summaries/2026-12-22-rename-keeps-book-path-executive-summary.md -->
<!-- guid: 223a5f41-54e7-4d8a-a0a8-f7ba3d7e4b31 -->

# Renaming a book no longer makes it claim its neighbors

## Executive summary

- When the app renames a book made of one file, the book now stays tied to that file. Before,
  it was tied to the whole folder, including any other books in it.
- A book made of several files is tied to its folder only when it has the folder to itself.
- This does not repair books that were already changed this way.

## Before

**What it was** — Applying new details to a book can rename its file. After the rename, the
app recorded the book as living in the file's folder instead of at the file itself. On
2026-12-22 one book ended up claiming a folder with about 90 other audio files.

**Why it mattered** — Anything that later moves, cleans up or compares books by where they
live could have treated other books' files as part of this one.

## What changed

The app now checks who else has files in the folder before it ties a book to it. If it cannot
tell, it uses the book's own first file, which never claims anyone else's.
