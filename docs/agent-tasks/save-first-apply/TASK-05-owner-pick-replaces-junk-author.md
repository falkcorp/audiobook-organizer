<!-- file: docs/agent-tasks/save-first-apply/TASK-05-owner-pick-replaces-junk-author.md -->
<!-- guid: 2f4617ae-4447-49f4-a43f-8319e642b743 -->

# TASK-05: an owner-picked match replaces a junk main author

**Effort:** M · **Owner decision:** 2026-12-16 card "Fix the junk main author", chose
"Fix now, drop junk credits". Narrows the 2026-09-14 add-only rule for owner picks only.

## Problem
`applyAuthorCredit` (`internal/metafetch/service_apply.go`, ~line 305) is add-only on every
path: it appends the candidate's authors and sets `book.AuthorID` only when empty. On
2026-12-16, 19 books the owner hand-applied kept junk main authors in front of the right one:
`['Roy Dotrice', 'George R. R. Martin']` (narrator), `['https:', 'kickass.to', 'user',
'Morrogoth', 'R. A. Salvatore']`, `['TheEdgeofWorlds', 'Martha Wells']` (folder name),
`['GraphicAudio [Seth Ring]', 'Seth Ring']`, `["Starship's Mage", 'Glynn Stewart']` (series).
Folders are named after the main author, so they stayed under the junk name too. Those 21 were
fixed by hand on 2026-12-16 (Mac notes `.claude/notes/2026-12-16-stale-apply/authors-*.json`).

## Rule to implement
On an OWNER-PICKED apply only (single-book dialog `ApplyMetadataCandidate`, and batch rows
with an owner-review pin: `ApplyOptions.OwnerReviewed` or `ReviewApproved`), when an existing
credit is junk, replace it:
- the match's authors become the credits, in the match's order, and the first is the main author;
- junk credits are removed; a junk credit that equals the book's narrator moves to the narrator
  field when that is empty;
- non-junk existing credits stay as additional credits (add-only still holds for real people).

Unattended applies (auto-fetch, unpinned batch, metadata upgrade) keep add-only exactly.

"Junk" (one predicate in `internal/personname` or `internal/authorcredit`, unit-tested):
- equals the book's narrator, or a narrator name of the candidate;
- equals the book's title, series name, or folder name (case/space/punct-insensitive,
  "TheEdgeofWorlds" == "The Edge of Worlds");
- `personname.IsDirtyAuthorName` is true, or it contains a URL/host ("https:", "kickass.to"),
  brackets with a publisher ("GraphicAudio [Seth Ring]"), or is "user";
- NOT junk: any name that agrees with one of the match's authors (`util.AuthorAgrees`).

History: the change-history row must record removed credits so undo-last-apply restores them
(check `internal/undo` and the `AuthorCredits{Before, After}` this function returns).

## Acceptance
- Tests on `applyAuthorCredit` (or its caller) for each example above: owner pick → match
  author main, junk gone; unattended apply → unchanged add-only behaviour.
- Undo-last-apply after an owner pick restores the old credits.
- Real co-authors survive an owner pick (`[A, B]` + match `A` → `[A, B]`).
- The organize/rename after the apply moves files to the new main author's folder.

## File ownership
`internal/metafetch/service_apply.go` (author step), `internal/authorcredit` (predicate),
tests. Coordinate with TASK-02 (same package, different file).
