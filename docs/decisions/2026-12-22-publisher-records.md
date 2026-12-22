<!-- file: docs/decisions/2026-12-22-publisher-records.md -->
<!-- guid: 647c3420-64ee-4c54-b61c-60193233af6c -->

# Publisher records own spellings; books keep the text

## Problem

A book's publisher is text. On 2026-12-22, 17,915 visible books carried 1,349 different strings, many of them one company ("Tantor Audio", "Tantor Media", "Tantor Media, Inc.", "Tantor"). Renaming the books fixes today's rows only: the next import brings the old spelling back. The owner asked for publishers to be shared records, so variants are merged once.

## Decision

- **One record per publisher:** `publisher:<id>` holds its name and every other spelling it owns; `publisher_fold:<fold>` holds the id that owns a spelling (`util.FoldKey`: case, accents, spacing and punctuation folded).
- **A book links to its record through the text it already stores.** There is no `publisher_id` on the book. A second copy of one fact drifts, as the narrator column and `book_narrators` did, and filling the id in on every book would write a full version row for each.
- **The store respells on write.** A create, or an update that changes the publisher, stores the record's name in place of a spelling it owns. That is one place, below every import, scan and metadata apply. History rows are taken from the stored book, so undoing an apply still matches.
- **A merge writes the records first, then the books.** Once the records are merged no new straggler can appear, and a run started again after a restart finds the books left by the spellings the kept record owns.
- **Undo:** each step is journaled before its write (`publisher_merge_records`, `publisher_merge_book`). A book edited since, or a record merged again since, is left alone and reported.
- **Records are made at boot** by `ReconcilePublishers`, named after the most used spelling. A write makes a new record only once that pass has finished, because one book cannot know the most used spelling. The pass changes no book.
- **Placeholders** ("Unknown", "not specified") get no record.

## Rollback

An older binary ignores both key families and reads books as before. Books it imports get their record at the next boot of a newer one. No level or schema change.

## Known limits

- A locked publisher typed by hand keeps its typed value in the book's field state after a merge; the book itself shows the merged name.
- Files keep their old publisher tag until something rewrites their tags. A rescan of an old tag stores the merged name.
