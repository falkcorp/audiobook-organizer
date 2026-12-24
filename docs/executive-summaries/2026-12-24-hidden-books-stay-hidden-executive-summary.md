<!-- file: docs/executive-summaries/2026-12-24-hidden-books-stay-hidden-executive-summary.md -->
<!-- guid: ce651296-75d9-4c4e-8835-6c4998b723eb -->

# A hidden book stays hidden everywhere

## Executive summary

- A book the owner hides from others no longer shows up in any list, history, log or download
  another user can open.
- Splitting or converting a hidden book keeps every new piece hidden.
- Hiding a book works at once, even for someone who is listening to it at that moment.

## Places that still named a hidden book

**What it was** — The library, search and the Audiobookshelf apps already left hidden books out.
Side pages did not: the metadata export, the lists of works, narrators and tags, the trash, the
history of jobs and merges, job logs, the dashboard and the diagnostics download.

**Why it mattered** — Someone who could not open a private book could still read its title or file
name there.

**The fix** — Every one of these pages now asks who is reading. An automatic check opens each page
of the web app as an ordinary user and fails if a hidden book is named, so a page added later
cannot bring the problem back unnoticed.

## New entries made from a hidden book

**What it was** — Splitting a book, converting it to another format, or finding a second version of
it made new library entries without the "hidden" mark.

**Why it mattered** — Ordinary upkeep could make a private book public with no message saying so.

**The fix** — New entries take the mark, the explicit setting and the list of people the book was
shared with from the book they came from.

## Hiding a book while it is in use

**What it was** — The apps kept lists for up to five minutes, and a playback that was already open
went on for up to a day.

**The fix** — Hiding, sharing or marking a book clears those lists at once and stops an open
playback for anyone who may no longer hear it.

## What this does not cover

- Anyone who manages user accounts still sees every book, as before.
- Text that names a book by a title or file name it no longer has is not recognized.
- Some totals still count hidden books, without naming them.
- A cover picture can still be fetched by someone who already has the book's internal id.
