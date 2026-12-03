<!-- file: docs/executive-summaries/2026-12-02-recently-added-date-added-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: 5e3b9c07-2d84-4a61-b7f0-8c1e6a49d235 -->
<!-- last-edited: 2026-12-02 -->

# Organized books no longer flood "Recently Added"

**Date:** 2 December 2026. One pull request. The merge commit is added when it
merges.

## Executive Summary

- AudioBooth's **Recently Added** shelf was filling up with books added months
  or years ago. Organizing a book makes a fresh copy of it in the library
  folder, and the program used the copy's creation time as the date the book
  was added. Every organize run therefore pushed a batch of old books to the
  top of the shelf, ahead of the books that had really just arrived.
- Books now keep a separate **date added**. An organized copy takes it from
  the book it was copied from, so it keeps the date the book first arrived.
  The shelf, the "added" date AudioBooth shows on every book, series and
  author, the library's "Date added" sort and filter, and smart playlists
  sorted by date added all use it. A book that has no separate date added
  uses its creation time, so nothing changes for books that were never
  copied.
- Copies made before this change still carry the wrong date. A new repair,
  **Fix the date added on organized copies** (Settings, Repairs, Version
  groups), finds the book each copy came from and sets the copy's date added
  to match. It shows a preview first and changes nothing until the owner
  applies rows. Every change can be undone. It never touches the audio files.
- The repair is careful about guesses. When a copy's history does not say
  which book it came from and more than one book could be the source, it
  leaves the copy alone and says why. Copies matched only by the weaker
  "same version group" link are marked for review. Doctor Who, Big Finish,
  Torchwood and Battlestar Galactica books are left for the owner to apply by
  hand.
- Still to do: transcoding a book to M4B and splitting a book also make new
  copies, and those copies still look newly added. That follow-up is on the
  TODO list.
