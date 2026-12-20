<!-- file: docs/agent-tasks/unified-review-queue/TASK-08-prod-check.md -->
<!-- guid: ddec0715-ba67-4989-9d6a-52e4fd3fa892 -->

# TASK-08: prod check and dupes switch-on

**Model:** Claude (needs prod and the owner) · **Priority:** P1 after deploy

1. After TASK-01..03 are live: compare `GET /api/v1/review/summary` counts with the
   lanes' own totals for the same filters. Time the call cold and warm.
2. With the owner: 20 metadata applies from the phone queue. Check each outcome and the
   book page; note any stale-card or queued-behind-a-run cases.
3. After TASK-07 is live: dupes spot check of 30 pairs from the trusted bands (whole-book
   evidence, true duplicates?). Only if clean, ask the owner to turn on
   `review.queue_dupes_enabled`, then remove the phone Dupes tab (small PR) and say the
   desktop Dupes and Metadata lanes are now the sections' full views.
4. For every card checked in 2 and 3: does the "Why this is here" text match what you see
   on the book pages? Any wrong or missing reason is a bug to file.
5. Write findings into `docs/plans/2026-12-20-unified-review-queue.md` §9 (new).
