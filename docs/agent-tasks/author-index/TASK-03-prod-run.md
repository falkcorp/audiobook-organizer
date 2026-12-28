<!-- file: docs/agent-tasks/author-index/TASK-03-prod-run.md -->
<!-- guid: 9b436641-5c65-4dc7-9e68-8be3c7febae3 -->

# TASK-03: run both fixers on prod and confirm the index is trusted

**Model:** Claude (production access) · **Priority:** P1 · **After:** TASK-01 and TASK-02 deployed

Once the grouped operations are deployed (`books.fix.authors`, design
`docs/plans/2026-12-21-grouped-fix-operations.md`), run steps 1-4 as one
**Fix authors and narrators** run instead: Check first, then Fix, and read each member's
line in the group result. Until then, run the members one by one as below.

1. Credit census (`books.maintenance.credit-census`, preview) for the before counts.
2. Combined-author fixer preview, then live (`{"mode":"live"}` on the start request,
   never `params.apply`). Then the resolver, preview, then live. Report each run's
   class counts and operation ids (revert handles).
3. Credits backfill preview, then live, for whatever the two fixers unblocked.
4. Census again. Then on the next natural boot, read the
   `author-books-index` line. Don't restart prod only for this.
5. After the next library scan, count the "tag disagrees" books whose author came back
   from the tag. If any did, report it: the owner decides whether to lock those fields
   or write the tag.
6. Whatever is still held goes to the owner as one review list (Repairs lane), with
   counts by reason.

## Result (2026-12-22 to 2026-12-27): done

- The index is trusted since the 2026-12-22 boot, with 1,972 uncovered books kept in
  memory.
- Both fixers ran from owner-approved lists, not in live mode over the whole plan. Each
  row was applied only when a fresh preview still proposed exactly the checked change.

| Run | Books | Operation (revert handle) |
| --- | --- | --- |
| Combined names | 654 | `01MAWAA35E4M84DX3TAB2DSC8M` |
| Main authors | 412 | `01MAWAHC1V9HWWGCCC79DT0FX7` |
| Combined names, second pass | 48 | `01MAWAQFKYRZ2XWD2HGD040R2M` |
| `author-id-repair` with `book_ids` | 77 | `01MAX7YQ6B35R5HM0BJA1XZGMY` |
| Combined names, one author's spelling | 4 | `01MAX7ZVC9A5G9MD5TZ1JKWW0C` |
| Junk authors, given list | 2 | `01MAX80GY3AN3V6243D3T849K0` |

Revert from the bottom row up. An empty-author purge in between would remove the records a
revert needs.

- Rows marked "(new author)" are refused when an earlier row of the same run creates that
  author. A second preview and apply picks them up.
- Credit census, 2026-12-22 to 2026-12-27 before the last three runs (other repairs also
  contributed): disagreeing books 6,269 -> 4,947, combined names 1,076 -> 483, AuthorID not
  credited 2,765 -> 1,726, not first 611 -> 414.
- The credits backfill was not run again over the library.
- Not checked: step 5 (tags read back by the next library scan).
- Still held: 25 `author-id-repair` rows that looked wrong and 96 it holds itself. Owner-manual
  books need the owner signed in, because the direct edit route refuses API keys.
