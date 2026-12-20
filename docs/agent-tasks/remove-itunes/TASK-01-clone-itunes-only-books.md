<!-- file: docs/agent-tasks/remove-itunes/TASK-01-clone-itunes-only-books.md -->
<!-- guid: d878c92a-245a-44be-a00f-1ea4cfd9d084 -->

# TASK-01: clone iTunes-only books into the library (prod)

**Model:** Claude (production) · **Priority:** P1 · **Topic:** `itunes-clone`

Owner (2026-12-19): move the books whose only copy is in the iTunes folder into the library.

1. Prod must run a build with #5455 (the clone op stats library copies).
2. Dry run `itunes.clone-into-library` (params `{}`). Save the result off-repo.
3. Apply with `apply: true` and `group_ids` from the dry run's `clone` decisions, in
   batches (start with 20, check them in Audiobookshelf, then larger). Not while
   `library.scan` runs (the op refuses anyway).
4. Disk census: for every live book with an active file under `books/itunes/**`, is there
   a live, organized book (same group or a library match) with a regular file on disk
   under the library root? Count the ones with none, by the dry run's skip reason.
   Target: 0. List any left (e.g. `has_missing_rows`, no version group) for the owner.
5. Record the numbers in this file and check TASK-01 off in `HANDOFF.md`.

Rollback: `rollback: true` with `group_ids` reverses a clone from its record.

## Results (2026-12-19, prod v0.235.17)

- Dry run 01MA7PKMQG8YRFHCYZ4C268KNM: 4,472 candidate groups, 49 to clone (20.6 GB).
  Reflink works (library and iTunes on one ZFS dataset, block cloning on).
- Applied all 49 (01MA7PW0TVA2XMTRNCAHZAE7NY 20 groups, 01MA7PZ57MGCE628MNE8E9NGCK 29):
  43 version clones, 6 mixed, 172 files, sizes verified on disk. None rolled back.
- The 6 mixed books each now have a cloned "- 02" file the same size as their existing
  library file but not byte-identical (likely the same audio, different tags): a dedup
  review item, not something to delete by hand.
- Census of what the op leaves: ~1,136 books whose only copy is still the iTunes file
  (156 skipped groups + 980 books the op never discovers). TASK-01b extends the op.

## Results for TASK-01b (2026-12-20, prod v0.235.35)

- Dry run 01MA8H7JJ4D913SPR072SPQ5AY: 1,277 candidate groups, 826 to clone (100 of them
  `destination_conflict_cloned_beside`), 451 skipped (412 `already_in_library`, 29
  `possibly_in_library`, 10 `owner_manual_only`); 138 files to adopt, 1,111 missing rows left
  as they are.
- Applied in five runs (20, 100, 250, 250, 206 groups): 801 cloned, 24 skipped at apply time
  as `already_in_library` (an earlier clone in the same pass now held them), 1 failed
  (`book:01M06C37K0WQWYK91CPVGBG2GV`, "file exists" on a destination; a sibling clone now
  holds its files). None rolled back. The first 20 were checked on disk: 764 files present,
  sizes equal to the dry run's.
- Census (dry run 01MA8K39F7ZJDG7TR77JRN2X75): 0 groups to clone; 437 `already_in_library` and
  29 `possibly_in_library`, each with a library copy whose file is on disk outside
  `books/itunes/**` (1,228 copy books, 28,867 files checked by `stat`). **Left: the 10
  `owner_manual_only` groups** (Big Finish idents, "Sylvester McCoy", "The Dimension of Lost
  Things", "To Boldly Go", "The Junkyard Loop", "The Clockwork Swan"): the owner's call.
- Data to clean up, not a clone fault: 13 cloned "books" are a whole iTunes author folder
  imported as one book (titled "Gene Wolfe", "David Weber", "Timothy Zahn" and so on, 300 to
  2,162 files each). Five "Gene Wolfe" books held the same 1,494 files: the first was cloned
  and the other four adopted those files, so five library books now share them.
