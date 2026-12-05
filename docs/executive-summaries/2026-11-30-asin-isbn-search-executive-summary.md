<!-- file: docs/executive-summaries/2026-11-30-asin-isbn-search-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: 9b4e2c71-5d8a-4f36-a1c9-7e3d6b0f2a85 -->
<!-- last-edited: 2026-11-30 -->

# Books are now also looked up by the catalog numbers in their names

**Date:** 30 November 2026. One pull request: metadata PR D (catalog numbers in the search). The merge commit is added when it merges.

## Executive Summary

- Many audiobook files and folders carry a store catalog number in their
  name: an Audible product code (ASIN), or a book's ISBN. When the library is
  scanned, those numbers are now read out of the names. ISBNs are checked
  with their built-in check digit. Numbers that only look like catalog numbers,
  such as years, plain ten-digit numbers or numbers inside longer codes, are
  ignored. If a book's files disagree about the number, none is kept.
- These numbers are kept as clues, separate from the book's own catalog
  numbers. They never replace a number the book already has, whether it came
  from the file's tags or someone typed it in. They also play no part in
  deciding which books are duplicates.
- When the system looks up a book, it now first asks the stores directly by
  catalog number: the book's own ISBN, or a number from its names. Only then
  does it search by title. Google Books is never asked this way.
- A match found by catalog number is judged by the same rules as any other
  match. A number in a file name might belong to a different book, so it is
  a clue and not proof. The match has to pass the same checks as any other
  match (title, author, series number, running time) before it can be
  applied automatically. The review screen shows "found via
  ASIN in folder name" (or similar), with the number.
- One older shortcut is closed. A folder named only by a catalog number used
  to have its match treated as certain. It is now judged on its evidence like
  everything else. A number the book itself stores, or one a person types as
  the whole search in the book's search box, is still trusted.
- Books whose earlier lookup found nothing are asked again once they have a
  new number to try. These repeat lookups count against the existing limit on
  repeat lookups per scheduled run, so they do not flood the stores.

## What is not done yet

- Books already in the library get their name numbers only when a scan
  rewrites them. A one-time background pass to read them for every book is
  on the to-do list. It waits until the current platform switch-over
  settles, and will be previewed on a 20-book sample before it is applied.
