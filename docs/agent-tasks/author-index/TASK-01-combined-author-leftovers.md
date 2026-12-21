<!-- file: docs/agent-tasks/author-index/TASK-01-combined-author-leftovers.md -->
<!-- guid: eb608c03-c764-45d9-b1f1-5b955930e30a -->

# TASK-01: settle the combined-author books the fixer still holds

**Model:** Opus · **Priority:** P1 · **Effort:** L · **Topic:** `combined-author-leftovers`

Read [README.md](README.md) first (production facts, the evidence rule, shared start
block).

## Why

About 2,350 books hold the author-books index untrusted because their author is a
combined record ("A, B" as one author). The combined-author fixer
(`maintenance.repair-combined-author-credits`, `internal/plugins/maintenance/combined_author_fixer.go`)
already splits the clean ones. Its 2026-12-19 preview (`01MA7PB7PNF3EMN9K18CYABVQ3`)
planned 2,882 rows: 589 applicable (all review risk), and it skipped the rest:
`skipped_names_a_title` 740, `skipped_split_refused` 681, `itunes` 287 (that hold has
since been removed). The skipped ones never get written, so the index never becomes
trusted.

## Group rule (2026-12-21)

This extends an existing member of **Fix authors and narrators**
(`internal/fixgroups/fixgroups.go`, `rp("maintenance.repair-combined-author-credits")`).
Don't add a second fixer for the held books: widen this one. If you must add a kind,
list it in that group in the same PR (CLAUDE.md "Adding a Fixer").

## What to do

1. **Re-measure first.** On a prod-shaped fixture, list which skip kinds remain now
   that the iTunes hold is gone. Don't design around the old numbers.
2. **Use evidence to settle `skipped_split_refused` and `skipped_names_a_title`.** For
   each held book, ask the README's evidence rule: if the book's applied Audible
   metadata (rule 2) or Audible author ids (rule 1) list the authors one by one, those
   ARE the split. Credit them by resolving each listed author the way the apply does
   (`internal/metafetch/service_apply.go`, `resolveListedAuthors`: ASIN first, then
   name), and drop the combined credit. New class: `split_from_applied_metadata`.
   Review risk, like the other primary-changing rows.
3. **A combined name that is really a title** (`skipped_names_a_title`) and has applied
   metadata: the applied author list replaces it; same class. Without applied
   metadata it stays held.
4. **Everything else stays held**, but the row reason must say which evidence was
   missing, so the owner's review can act on it.
5. **`author_source_combined` in the credits backfill:** when the combined record is
   `Book.AuthorID` itself, this fixer already moves the primary to the first part.
   Check that its rows cover every book the backfill files under
   `author_source_combined` and `author_join_combined`. Add any shape it misses (for
   example, a book with no join where only `Book.AuthorID` is combined).
6. Keep concurrency as it is (the planning pass is already a worker pool). Don't add a
   new sequential library loop.

## Tests

- A fixture per new path: refused split with applied Audible metadata (written), same
  without it (held, reason names the missing evidence), title-shaped name with
  metadata (written), namesake (two live records for one part, held as ambiguous),
  user lock (held).
- Revert test: apply then the operation's revert restores the exact credit list.
- Run the credits backfill's census on the fixture after the apply: the book is no
  longer in `author_join_combined` / `author_source_combined`.

## Done when

- One PR, previews by default, every write journaled and revertable.
- HANDOFF row 30a checked off.
