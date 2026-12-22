<!-- file: docs/executive-summaries/2026-12-22-organize-keeps-who-can-see-executive-summary.md -->
<!-- guid: f46272fa-e2a1-4b11-b169-c4234fe47912 -->

# Organizing a book keeps who may see it

## Executive summary

- When the app organizes a book into the library folders, it makes a new library entry for
  it. That entry now keeps the "hidden from others" and explicit marks and the list of
  people the book was shared with. Before, all of these were dropped.
- The new entry also keeps the decimal in a series number, the description, genre, subtitle,
  ratings and review status.
- Books organized before this change are not repaired by it. They still need a check.

## Who may see a book

**What it was** — The new library entry was filled from a fixed list of details. The marks
that control who can see a book were added to the app later and never joined that list.

**Why it mattered** — A book the owner had hidden could become visible to every user once it
was organized, with no message saying so.

**The fix** — The new entry takes these marks from the saved copy of the original book, read
again at the moment the entry is made, so a mark set during a long file copy counts too.

## Details about the book

**What it was** — The same list also left out the exact series number, description, genre,
subtitle, second series, ratings and review status.

**Why it mattered** — Book 5.5 of a series was shown as book 5, and details someone had
filled in or approved disappeared from the entry people see.

**The fix** — These details are carried over in the same step. Details that describe one
audio file, and not the book, are still left out on purpose.

## Still to do

- Find library entries made before this change whose original is hidden or explicit, and
  repair them.
