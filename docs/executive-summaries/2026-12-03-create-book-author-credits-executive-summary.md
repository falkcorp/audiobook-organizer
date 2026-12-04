<!-- file: docs/executive-summaries/2026-12-03-create-book-author-credits-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: c2f6a9d4-81b3-4e57-a0d9-3b7e5f1c8a62 -->
<!-- last-edited: 2026-12-03 -->

# New books now get their author recorded

**Date:** 3 December 2026. One pull request. The merge commit is added when it
merges.

## Executive Summary

- On 3 December a check of the server found that 15,435 of the 33,675 books
  AudioBooth can see showed **no author at all**. The author was known to the
  program, but it was not written into the list that AudioBooth reads.
- The cause: when the program created a new book it saved the book and left
  the "who wrote this" list for a second step. Several of the ways a book gets
  created never took that second step. The main one is the library scan, which
  recorded the extra authors of a book with two or more authors, and nothing
  at all for a book with one.
- Now the author goes in at the same moment as the book, in one save, so a
  book can no longer exist with its author missing. Books with several authors
  keep them in order. The M4B copy made when a book is converted carries the
  original's authors too.
- The program stays careful about guesses. If a book's author is a placeholder
  such as "Unknown Author", points at an author that no longer exists, or
  disagrees with the author the book is filed under, nothing is written; those
  books stay in the repair's review lists.
- This does not repair the 15,435 books that already exist. That is the job of
  the existing **credits backfill** repair, which has not been run yet. It
  shows a preview first and changes nothing until the owner applies it, and
  every change it makes can be undone. Books it will not fill by itself (iTunes
  books unless allowed, books whose author a person locked, placeholder
  authors, and books with no author recorded anywhere) appear in its report
  under their reasons.
- Narrators were not affected: they were already being filled in after the
  book is saved.
