<!-- file: docs/agent-tasks/unified-review-queue/TASK-05-attention-and-regroup-cards.md -->
<!-- guid: 3afeacdf-b811-4cca-a2fa-f3f249a43e5e -->

# TASK-05: Needs-attention and Folder-group sections

**Model:** Sonnet · **Priority:** P2 · **Effort:** M · **Topic:** `inbox-attention`

Needs TASK-03.

## Build

1. Folder groups: move `ReviewCard` from `web/src/mobile/screens/MobileReviewQueue.tsx`
   into `components/inbox/regroup/RegroupCard.tsx` (same behaviour: default action from
   the payload, approve sends `updated_at`, destructive defaults confirm, 409 reloads the
   card). `MobileReviewQueue` becomes the section's full view.
2. Needs attention: two kinds of card.
   - `review_queue` rows in `needs_attention`: Retry (approve again with the recorded
     action) and Open in Queue lane. Read `handlers/review/handler.go` `AbandonApply`
     and the reapprove tests for what is allowed.
   - Metadata books in the `failed_apply` chip: the failed stage and reason from
     `GET /audiobooks/:id/outcomes`, actions Retry apply (same as the Metadata card's
     Apply) and Open book.
3. Reasons (plan §4.5): folder-group cards say what the classifier saw (file names,
   disc numbering, one or several titles/authors) and why it recommends the action, from
   the payload's evidence; needs-attention cards say what failed, at which step, and what
   Retry will do differently (or that it won't). Add `reasons` to the payload/response
   server-side if the evidence isn't already there.
4. Section order: Metadata, Needs attention, Duplicates, Folder groups, Authors & series,
   Repairs.

## Tests

Card behaviour parity with the old mobile card (port its tests); needs-attention retry
calls approve with the recorded action; failed_apply card shows the reason. `make web-test`.

## Done when

Tests pass, `changelog.d/` fragment, HANDOFF row checked.
