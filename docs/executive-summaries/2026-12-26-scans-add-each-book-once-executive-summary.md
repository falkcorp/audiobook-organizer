<!-- file: docs/executive-summaries/2026-12-26-scans-add-each-book-once-executive-summary.md -->
<!-- guid: 3563bfab-81b6-4586-96b0-8a10515b42eb -->

# Scans add each new book once

## Executive summary

- Loose pieces of a book no longer come in as separate books.
- A half-finished entry is no longer filled up when the whole book is already listed.
- A new book that lies in two folders comes in once.
- A book no longer gets a second copy of audio it already has.

## Eighty books that were one

**What it was** — A test run of a library scan, which saved nothing, showed that 129 of 301 new
entries would have been single files from seven folders. One book would have come in as 80 entries.

**Why it mattered** — Each piece would have shown up as a book of its own in the library and in
the listening apps.

**The fix** — Files in one folder whose names differ only by a number, and whose lengths fit
pieces of a book, are held back and listed. Folders with several whole books still come in.

## The same book twice

**What it was** — At least 17 new books lay in two folders and would have come in twice. Seven
entries with one file or none would have been filled up into a second copy of a book the library
already lists.

**Why it mattered** — Duplicates split listening progress and have to be cleaned up by hand.

**The fix** — The scan compares a new book with those already listed and with those coming in at
the same time, by content or by name, author and length. The second one is held back and listed.
A person can still import it by hand, for example when it is another recording.

## A second copy inside a book

**What it was** — In the test, 13 listed books would have been given a file they already have. The
copies were a few seconds longer or shorter, and the scan allowed a difference of one second.

**Why it mattered** — Such a book plays part or all of its audio twice.

**The fix** — The scan now also looks at the name and the part number, and allows up to one
percent of difference in length. Real missing parts are still added.
