<!-- file: docs/agent-tasks/contributor-dupes/README.md -->
<!-- guid: b6d70159-6ecd-4a85-a40c-82789c7b0705 -->

# Contributor dupes: narrators, publishers, a cleaner author list

Owner ask (2026-12-21): "Where's my page to start dealing with author and narrator
dupes?" and make sure no combined names ("A, B", "Name - translator") show up in search
or browsing. He also floated publisher as a list; one edition has one publisher, so the
fix there is merging spelling variants, not a list.

## What exists

- **Authors:** Review → Authors lane (`/review?lane=authors`). Groups come from
  `dedup.FindDuplicateAuthors` (`internal/dedup/author.go`) through
  `books.dedup.author-scan` into the dedup list cache key `author-duplicates`, served by
  `GET /api/v1/authors/duplicates`. Merge: `POST /api/v1/authors/merge`
  (`entities_ops.go` `MergeAuthors`). "Mark as narrator":
  `POST /api/v1/authors/:id/reclassify-as-narrator`. Until PR #5613 the native scan
  never filled the cache, so the page was always empty.
- **Series:** same lane, `view=series`, `/series/duplicates` + `/series/merge`. This is the
  closest template for narrators.
- **Narrators:** records (`store.Narrator{ID, Name}`) and per-book lists
  (`book_narrators:<bookID>`, `BookNarrator`), plus the free-text `Book.Narrator`.
  `narrator_bookref.go` explains both. No duplicate finder, no merge, no alias.
- **Publishers:** one free-text `Book.Publisher` string. `internal/authority` holds
  `ref_pub:` rows (fold, display, variants) from the Audible catalog.

## Prod census (2026-12-21, v0.235.82, read-only)

| | Records | Combined / role names | Duplicate groups |
| --- | --- | --- | --- |
| Authors | 15,875 (7,622 on no book) | 1,857, 622 on books, 1,153 of 31,097 browsable books | 419 groups (913 records) by name fold; the scan's fuzzy pass found 2,648 |
| Narrators | 3,588 (709 on no book) | 18, 4 on books | 31 groups (66 records), e.g. R.C. Bray 168 / R. C. Bray 7 |
| Publishers | 17,915 books with one | 133 strings, mostly false positives ("Simon & Schuster") | 102 groups, 10,889 books, e.g. Tantor ×5 (~1,700 books) |

Combined-author splitter (`maintenance.repair-combined-author-credits`) plan
01MACVWET7NFTWX00R2K3459Y1: 2,910 rows, 919 ready (review risk), skipped: names a title
747, split refused 655, owner manual 158, doubled author 157, anthology 90.

## Tasks

| # | Task | Model | Deps |
| --- | --- | --- | --- |
| [TASK-01](TASK-01-narrator-dupes.md) | Narrator duplicate finder + merge + Narrators view in the Authors lane | Opus | none |
| [TASK-02](TASK-02-author-dupe-list-quality.md) | Author dupe list: keep combined and junk records out of person groups, fold accents and run-together initials | Sonnet | none |
| [TASK-03](TASK-03-publisher-variants.md) | Publisher variant groups + rename-across-books, Publishers view | Sonnet | TASK-01 (shares the lane view pattern) |

Combined author names themselves are author-index TASK-01 (HANDOFF 30a); don't redo it
here. Every new fixer joins the **Fix authors and narrators** group
(`internal/fixgroups/fixgroups.go`, CLAUDE.md "Adding a Fixer"). Merges are owner
decisions: nothing here merges without a person clicking.
