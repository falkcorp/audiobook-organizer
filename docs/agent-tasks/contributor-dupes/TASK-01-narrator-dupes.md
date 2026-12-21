<!-- file: docs/agent-tasks/contributor-dupes/TASK-01-narrator-dupes.md -->
<!-- guid: 642b075f-ae66-4dcd-a8e7-2e14a591927c -->

# TASK-01: narrator dupes page

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Topic:** `narrator-dupes`

Read [README.md](README.md) first.

## Goal

The owner can open Review → Authors, switch to **Narrators**, see groups like
"R.C. Bray (168 books) / R. C. Bray (7)" and "Ramón de Ocampo ×3", and merge each group
into one narrator in one click, with undo.

## Build

1. **Finder.** Reuse `dedup.FindDuplicateAuthors` rather than writing a second matcher:
   adapt `[]store.Narrator` to the author shape (ID, Name) or lift the matcher to take
   `(id, name)` pairs. Book counts come from one pass over `book_narrators:` (see
   `narrator_bookref.go`; never from the memdb projection). Unicode-normalize (NFC) before
   folding: prod has two "Ramón" records that differ only in accent encoding.
2. **Scan kind** `books.dedup.narrator-scan`, ReadOnly, modelled on
   `books.dedup.author-scan` in `internal/server/duplicates_ops.go`. Fill the dedup
   cache key `narrator-duplicates` with `Cache: s.dedupCacheSink()` (PR #5613: a native
   scan that skips the cache leaves the page empty). Routes
   `GET /api/v1/narrators/duplicates` and `POST /api/v1/narrators/duplicates/refresh`
   (`handlers/duplicates`, `legacy_manifest.go`, `route_starts.go`,
   permission `library.view` / `library.edit_metadata`).
3. **Merge kind** `books.dedup.narrator-merge`, `POST /api/v1/narrators/merge`
   `{keep_id, merge_ids, name?}`. Per book holding a loser: rewrite the
   `book_narrators` list to the keep id (drop a duplicate entry, keep positions), rewrite
   the loser's name in `Book.Narrator` text, journal the old list + text for undo,
   bounded worker pool partitioned by book id (CLAUDE.md concurrency). Then delete the
   loser rows. Optional `name` renames the keeper. Write-back to files and the ABS
   sync follow the same path a narrator edit on a book takes today; find it, don't
   invent one. Invalidate `narrator-duplicates` after.
4. **Combined narrators** (18 on prod, e.g. "Nicola Barber (Narrator), Scott Aiello
   (Narrator)", "Narrated by X"): list them as their own section in the view with a
   "split" action that uses `util.SplitCreditNames` + the role strippers already in
   `internal/metadata/contributor_roles.go`. Small; do it here.
5. **UI.** In `useAuthorsLane.ts` / `AuthorsPanel.tsx` add a third view next to
   authors and series: `view=narrators`. Same group card, same keep/exclude choices,
   no "mark as narrator" button. Right-click / ⋮ menu per the shared row menu.
6. **Fix group.** Add the scan as `CheckOnly` and the merge as `NeedsInput` under
   `Authors` in `internal/fixgroups/fixgroups.go`.

## Tests

Finder: dotted vs spaced initials, NFC vs NFD accents, "Last, First". Merge: a book that
already lists both keeper and loser ends with one entry; undo restores the exact list and
text; a second merge of the same loser is a no-op. Frontend: Vitest for the view switch.

## Done when

Deployed, scan run on prod, owner sees the R.C. Bray group. Report group count.
