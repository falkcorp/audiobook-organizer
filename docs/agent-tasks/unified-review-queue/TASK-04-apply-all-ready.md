<!-- file: docs/agent-tasks/unified-review-queue/TASK-04-apply-all-ready.md -->
<!-- guid: 2ad7e4b0-c72e-4ec7-b9ee-7a5388cdec1d -->

# TASK-04: Metadata "Apply all ready (N)"

**Model:** Sonnet · **Priority:** P1 · **Effort:** S-M · **Topic:** `inbox-apply-all`

**Only if the owner said yes to decision D4** (plan §7). Needs TASK-03.

## Build

1. A button on the Metadata section header (phone and desktop): "Apply all ready (N)".
   "Ready" = the section's list with no gate warning on the card. N comes from the list
   query, capped by `bulk_apply_max_items` from the page response.
2. Confirm dialog: N, the first 5 titles, "you can undo each book from its page".
3. Get ids + pins with `getReviewMatchingIds(params, signal, { pins: true })` for the same
   filter, send `batchApplyFromCache(ids, undefined, pins)` (pins carry origin
   `review_bulk`), then follow the run with `pollOperationV2`. Do not reimplement the
   lane's batching; if the list is over the cap, apply the first cap's worth and say how
   many are left.
4. Summary card when the run ends: applied N/M, refused by plain reason, up to 12 refused
   titles (the server's result already has these since PR #5475). Then reload the section.
5. Never offered for any other section.

## Tests

Vitest: cap respected; confirm required; pins sent with `review_bulk`; summary shows
refused reasons; button absent on non-metadata sections. `make web-test`.

## Done when

Tests pass, `changelog.d/` fragment, HANDOFF row checked.
