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
- Now, when the program knows who the author is, the author goes in at the same
  moment as the book, in one save, so a new book is no longer created with a
  known author left out. Books with several authors keep them in order. The
  Copies of an existing book (a split-off version, an organized copy, the M4B
  made when a book is converted) are given exactly the authors of the book they
  came from, in the same order, and none when the original has none, so a book
  the owner fills in by hand cannot get an author through its copies.
- The program stays careful about guesses, and in these cases a new book is
  still created without an author, left for the repair's review lists: the
  author is a placeholder such as "Unknown Author", points at an author that no
  longer exists, or disagrees with the author the book is filed under; the book
  is one of the Doctor Who, Big Finish or Torchwood books the owner fills in by
  hand, or sits in the live iTunes library; a person locked the book's author;
  or the program could not read the author's record. A failed read never stops
  a new book from being created; the one exception is a book created with an
  author list that already has an older list stored, where the older list has to
  be read to be replaced cleanly.
- This does not repair the 15,435 books that already exist. That is the job of
  the existing **credits backfill** repair, which has not been run yet. It
  shows a preview first and changes nothing until the owner applies it, and
  every change it makes can be undone. Books it will not fill by itself (iTunes
  books unless allowed, books whose author a person locked, placeholder
  authors, and books with no author recorded anywhere) appear in its report
  under their reasons.
- Narrators were not affected: they were already being filled in after the
  book is saved.
