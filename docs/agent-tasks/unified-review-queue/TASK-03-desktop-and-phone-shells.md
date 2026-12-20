<!-- file: docs/agent-tasks/unified-review-queue/TASK-03-desktop-and-phone-shells.md -->
<!-- guid: b2db148e-98c5-43cb-83dc-b7ea1c976d1d -->

# TASK-03: desktop "All" lane, phone Review tab, badges

**Model:** Sonnet · **Priority:** P1 · **Effort:** S-M · **Topic:** `inbox-shells`

Needs TASK-01 and TASK-02 merged. Read the plan §4.4.

## Build

1. Desktop: add lane `all` to the `ReviewLane` union, `LANES` and the front of
   `LANE_ORDER` (`web/src/components/review/lanes/index.ts`). It renders `InboxView`.
   `ReviewWorkspace` opens on `all` when the URL names no lane (today `metadata`; update
   the long comment at the top of the file to say why). `?lane=all&section=<id>` scrolls
   to a section. Section headers link to the full lane (`?lane=metadata`, ...).
   Every existing deep link must keep landing where it does now (`?book=` and `?band=`
   still mean dupes). Update `docs/reference/ui-deep-links.md`.
2. Nav badge: `useReviewCount` reads `total_actionable` from the summary (poll every 60 s,
   matching the server cache). Keep `useReviewStore`'s `/review/count` for the Queue lane.
3. Phone (`web/src/mobile/MobileApp.tsx`): Review tab renders `InboxView` (first 5 per
   section); "More" goes to `/books/m/review/:section`. The old `MobileReviewQueue` list
   becomes the regroup section's full view in TASK-05; until then keep it reachable from
   the Folder groups section. Show the badge on the Review tab. Keep the Dupes tab (TASK-08
   removes it).

## Tests

URL tests: bare `/review` opens All; `?lane=metadata`, `?book=`, `?band=` unchanged
(extend `ReviewWorkspace.urlState.test.tsx`); badge reads the summary; phone Review tab
shows sections. `make web-test`, and the review e2e specs if any touch the default lane.

## Done when

Tests pass, `changelog.d/` fragment, HANDOFF row checked.
