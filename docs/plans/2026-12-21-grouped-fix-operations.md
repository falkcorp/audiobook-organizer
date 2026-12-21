<!-- file: docs/plans/2026-12-21-grouped-fix-operations.md -->
<!-- guid: 6f1c0d2e-8a47-4b39-9e15-3c7a2b9d4f60 -->

# Group the fixers into a few operations

Owner ask (2026-12-21): replace the long list of separate fixes with a few operations
such as "Fix authors". The default run does every sub-check and fix; an advanced view
lets you tick only some. Writers of a new fix must look at what exists first and extend
it or add it to a group.

## 1. What exists today

There are three families of fix-like operations. Counts are from the source at
`1edd30cb`.

| Family | Where | Count | How you run it today |
| --- | --- | --- | --- |
| Repairs-lane fixers (`books.repairs.<id>`) | `internal/repairs` + `*_fixer.go` | 26 | Review → Repairs lane: plan, read rows, apply chosen rows |
| Manual maintenance jobs | `internal/maintenance/jobs` | 32 | System → Maintenance → Manual fixes card (one flat list) |
| Maintenance kinds (`books.maintenance.*`) | `internal/plugins/maintenance` | ~110 | Schedules, API, a few cards; most API-only |

So the answer to "don't we already have one of those?" is partly yes:

- The Repairs lane already shows its 26 fixers under 8 headers (`repairs.Meta.Group`:
  Duplicates, Titles, Authors, Series, Metadata, Files, Versions, Imports). The groups
  are display only: there is no "run the whole group" button, and the other ~140
  operations are not in them.
- Parent operations that run other operations in order already exist:
  `books.maintenance.library-optimize` (4 children, checkpointed, resumes after a
  restart) and the dedup "run all" chain. The group runner reuses that shape.
- The author-index TASK-02 "new fixer" overlaps `books.maintenance.author-id-repair`,
  which already repairs dangling and duplicate author ids. See §6.

## 2. The groups

Eight groups, each one operation. The ids are the kinds `books.fix.<group>`. The exact
member lists live in `internal/fixgroups/fixgroups.go`; this table is a summary of
the 161 operations sorted at `1edd30cb` (124 in groups, 37 housekeeping, tools or
child batches).

| Group (title) | Members, in run order (draft; the lint in §5 makes the list exact) |
| --- | --- |
| **Fix authors and narrators** (`authors`) | conjunction repair, junk authors, split combined credits, strip numbering and merge, author id repair (dangling, tombstoned), resolve author conflicts (new, §6), link path authors, author Audible ids, credits backfill, production-company authors, author/narrator swap, read-by narrator, split joined narrators, refetch missing authors. Check-only: author split scan, title-fragment scan, whitespace collisions, Unknown Author audit, credit census. Off by default: purge empty authors and narrators, AI author dedup. Advanced only: merge an operator-confirmed author list |
| **Fix titles** (`titles`) | junk titles, titles parsed from folder names, swapped title and author, strip chapter prefixes, leaked chapter-tag titles, revert scan-rewritten titles |
| **Fix series** (`series`) | series with a book number in the name, duplicate and empty series, series named after the author, phantom series ids, cleanup series. Held: `dedup.series-normalize` (must not run yet) |
| **Fix duplicates and split books** (`duplicates`) | Check-only by default: every dedup scan and triage. Off by default (they merge or trash): duplicate copies, folder-sized books, fragments, leftover one-chapter books, mistaken merges, partial-download copies, same-path dupes, chapter-group merge, Unknown Author purge |
| **Fix versions** (`versions`) | main version of each book, version-group primary repair, relink old imports, retire trashed books, date added on copies, fix version groups, primary flags, repoint to the chapter copy, copy metadata from another version |
| **Fix files and paths** (`files`) | relink missing files, missing-file audit/repair/repoint, mark missing, recover by size, repoint to folder audio, unrecorded renames, unlinked books, directory books, orphan book_file rows, file modes, empty folders, organize mess, integrity check, path collision report, malformed m4b remux. Off by default: m4b transcode (slow). Advanced only: rewrite a path prefix, repoint rows at a named file |
| **Fix metadata and tags** (`metadata`) | status of fetch-filled books, refetch lost matches, franchise tags, lossless tags, external ids, ids from names, durations, chapters, folder covers, aggregates, source hashes, file hashes, composer tags, duration mismatch. Off by default: metadata refresh and bulk write-back (network, file writes), cover text read (AI) |
| **Check indexes and records** (`indexes`) | every index verify/repair (at-path, hash, AcoustID, review status, identification, op journal, activity filter), combine journal check, signature audit, library state, merged user state, transcribe status, ABS sync ids, merge undo pointers |

Not fixers, so not in a group. They keep their own place:

- **Housekeeping** (scheduled cleanups): activity log compaction, journal and report
  pruning, temp and transcode temp files, trash, tombstones, purge deleted, old logs,
  old backups, store compaction, metrics TTL, snapshot pruning, retention, library
  optimize.
- **Tools** (need input, import data, or run a pipeline): Deluge import, user merge,
  provenance capture/export, sidecar migration, legacy author-books retire, the intro
  transcription pipeline, authority build, Audible and master-list read status, library
  state import.

## 3. How a group run works

- **Two buttons per group: Check and Fix.** Check runs every default member as a
  preview and reports what each would change. Fix runs them for real, in order.
- **Order is fixed per group** and members run one after another, because later members
  read what earlier ones wrote (for example credits backfill after author id repair).
  Different groups can run at the same time.
- **Repairs-lane members**: Fix runs the plan, then applies every applicable row marked
  low risk. Rows marked "review" are not applied; they stay in the Repairs lane for you,
  and the group result says how many.
- **Defaults**: Check previews every member, merges included. Fix runs a member by
  default unless it removes or merges library data, costs AI or network money, rewrites
  audio files, or is very slow. Those show their reason and run only when ticked in
  Advanced. Bulk trash, merge and purge stay your call.
- **Members that need input** (an uploaded list, a path) show in Advanced, disabled,
  with the reason. They never run from the group.
- **Result**: one line per member (changed, held for review, failed, skipped), each
  linking to its own run, so its revert still works.
- **Restart**: the group saves which members finished and re-attaches to the one in
  flight, like library-optimize.
- **One member failing** does not stop the others; the group ends "partly done" and
  lists the failure.

## 4. Adversarial review (holes found, and the fix)

1. *"Default runs everything" would merge and trash books without a look.* Members that
   remove or merge data default off and say so; Check is always safe.
2. *A Check run's counts for later members ignore earlier members' fixes.* The result
   says counts are "before earlier steps ran". Fix re-plans each member when it starts.
3. *Repairs plans need approval.* Pressing Fix is the approval for low-risk rows only.
   Review rows wait for you, same as today.
4. *Two runs of one group at once.* Each group has its own concurrency key; a second
   start queues.
5. *A member's schedule fires while the group runs it.* The member's own key queues one
   behind the other; the group waits (it doesn't double-run).
6. *Permissions.* The group needs each member's start permission; members you can't
   run are hidden and skipped, and the kernel checks children at start.
7. *Groups hide which operation did what, so revert gets harder.* Every member is still
   its own run with its own revert.
8. *A new fixer added outside a group silently disappears from the UI.* The lint in §5
   fails the build.
9. *Group runs make the scan wait longer.* The group parent holds no locks; members
   keep their own. Making every member per-book is the thread
   "Let every job run beside the scan" (repairs kinds share one global key and a
   kind-wide books write today). This plan does not change member locking.
10. *`dedup.series-normalize` must not run yet.* It is a held member, never default.

## 5. The rule for new fixers, and its lint

- `internal/fixgroups` holds the one table: group → ordered members, each with
  default-on, a reason when off, and "needs input". Housekeeping and Tools have their
  own lists with a one-line reason each.
- A test boots the registered kinds and fails when a kind that writes library data is
  in no list, or in two. The failure message points at this doc.
- `CLAUDE.md` gets a short rule: before adding a fixer, read the group's members and
  extend one when it covers the same rows; a new one joins a group in the same PR.

## 6. Author-index tasks become "Fix authors" members

- **TASK-01** (combined-author leftovers) extends the existing "Split combined author
  credits" fixer. It already said so; it now names its group.
- **TASK-02** no longer adds a fixer for everything. Dangling and tombstoned ids are
  already `author-id-repair`'s job, so TASK-02 extends that kind with the evidence rule
  (Audible id, applied match, file tag). Only the classes nothing covers today
  (snapshot conflict, not primary, same name twice) become a new member, "Resolve
  author conflicts", in the Fix authors group.
- **TASK-03** (prod run) runs Fix authors → Check, then Fix.

## 7. PRs, tests, rollback

1. This doc, `internal/fixgroups` table, the lint test, the CLAUDE.md rule, and the
   author-index task file edits.
2. The `books.fix.<group>` parent kinds (shared runner from library-optimize) and
   `GET /api/v1/fix-groups`. Tests: order, defaults, a failed member, resume after
   restart, preview mode never enqueues a live child, review rows not applied.
3. UI: a "Fix library" card with eight groups (Check, Fix, Advanced checkboxes)
   replaces the flat Manual fixes list; the Repairs lane rail uses the same groups.
   Vitest for the card.
4. Fold the Repairs lane's own `Meta.Group` into `fixgroups` so there is one list.

Rollback: each PR is additive until step 3; reverting step 3 brings the old card back.
No stored data changes.
