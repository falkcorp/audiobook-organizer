<!-- file: docs/plans/2026-12-03-mixed-format-5175-repair-design.md -->
<!-- version: 1.0.0 -->
<!-- guid: e3b6a1d4-5c92-4f08-87a1-6d2f0b9c3e57 -->
<!-- last-edited: 2026-12-03 -->

# Repair design: mixed-format books built by #5175

Status: design only. Nothing here is implemented.

## Problem

PR #5175 let untagged files fold into an album book even across formats. Folders
scanned after it deployed (about 23:34Z on 2026-12-03) can therefore own one book
whose live `book_file` rows span more than one audio extension, for example `.mp3`
plus `.m4b`. PR #5191 narrows the fold to same-format, distinct-position files, so
on the next scan the folder regroups into two groups. Both groups are claimed
through the single-owner check in `internal/scanner/file_ownership.go`: the
existing book owns files that are not in either new group's file set, so each
group is refused with "the files are part of a larger book that owns other files
too", and `needs_rescan` never clears. The books stay mixed and frozen until
something splits them.

PR #5194 does not cover this refusal.

## Goal

Turn each mixed book into two books, one per format group, linked as versions of
the same work. No `book_file` row is deleted. Every row keeps its id, hash,
fingerprint and journal history.

## Selection

A book is a candidate when its non-retired `book_file` rows span more than one
extension and it was modified at or after the #5175 deploy. The 2026-12-03 prod
measurement used `GET /api/v1/audiobooks?sort_by=updated_at` newest first, then
`GET /api/v1/audiobooks/:id/files?disk_check=false`, and found 13 books, all
modified rather than created. The script is
`.claude/notes/pc-tools/split-repair/m11_mixed_format_5175.py` (read-only).

Not every mixed book is a #5175 casualty: a deliberate mixed-format edition exists.
The repair therefore only touches a book whose folder, re-grouped by the post-#5191
rules, yields at least two groups, and whose rows were all created or last moved at
or after the deploy. A book that fails either test is listed, not repaired.

## Method

For a candidate book B with rows R:

1. Partition R by extension into groups G1..Gn (n is 2 in every measured case).
2. Keep B as the owner of the largest group, ties broken by the group holding the
   byte-order first path. This keeps B's id, user state, ABS mapping and journal.
3. For each other group Gk, create a new book Nk copying B's metadata (title,
   authors, narrators, series, work id, cover, ASIN and other external ids). Set
   `format` from the group's extension, `file_hash` from its first file, and
   `file_path` as the scanner would for that group.
4. Repoint, never copy or delete: update each row in Gk so `book_id` is Nk. The row
   id, `file_hash`, fingerprint columns and `created_at` are untouched.
5. Link B and every Nk as versions: one shared `version_group_id`, exactly one
   `is_primary_version`. Keep B primary unless the group split makes another the
   better primary by the existing version-ranking rule.
6. Recompute B's and Nk's derived fields (duration, file count, size, track
   positions) from their rows, and set `added_at` on each Nk from B so the library
   does not show new books (see the added-at derived-rows rules).
7. Clear `needs_rescan` on B and Nk so the next scan sees two books whose files
   match their groups and passes the single-owner check.
8. Write one journal `opchange` per book, recording B's prior row set, so the
   whole repair undoes by repointing the rows back.

Rows with `missing` or `retired` set move with their extension group; a retired row
with no live sibling stays on B.

## Safety rules

- No `book_file` row is deleted at any step. A step that appears to need one stops
  the run for that book and reports it.
- A book is skipped, and reported, when any of its files sits under a Deluge
  torrent still below 100 percent, when the book has an open scan or organize
  operation, or when two groups share a `file_hash` (that is a duplicate-content
  case for the dedup path, not a split).
- A book already linked into a version group with other members is skipped and
  listed: splitting it needs a decision about which group member the new books join.
- The run uses the repairs framework (trial, then approve, then apply) and never
  runs the scanner's own fix-library-states path.

## Rollout

1. Preview. A read-only repair preview lists, per candidate, the groups, the
   extensions, the row counts and the proposed primary, and writes nothing. The
   count must match the read-only measurement above (13 on 2026-12-03, re-measured
   on the day).
2. 20-book sample. Apply to at most 20 books (all 13 if fewer), chosen by the same
   row selection the full apply uses, so sample and rest cannot differ. Then verify
   per book: row count before equals row count after across B and Nk, no row lost,
   one primary per group, files list of each book is one extension, `needs_rescan`
   clear, and a follow-up scan of the folder yields no refusal and no new book.
3. Apply to the rest, in batches with the same verification, stopping on the first
   book that fails any check.
4. Rollback. Each book has its journal entry; undo repoints the rows back to B,
   deletes the empty Nk books (they own no rows by then) and restores B's version
   fields.

## Prerequisites

- #5191 deployed, so a rescan does not rebuild the mixed book.
- No new mixed books appear after the deploy: re-run the measurement script, expect
  zero created after the #5191 deploy time.

## Open questions

- Whether the ABS item mapped to B should stay on the largest group or follow the
  format a client already plays; the default above is the largest group.
- Whether the two books should be primary and alternate version in the UI or two
  independent books. This note assumes versions, as the task asked.
