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
