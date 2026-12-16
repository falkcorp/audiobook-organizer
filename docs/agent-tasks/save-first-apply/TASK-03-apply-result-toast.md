<!-- file: docs/agent-tasks/save-first-apply/TASK-03-apply-result-toast.md -->
<!-- guid: b63b1c65-8ca8-44a6-b661-1aea267527eb -->

# TASK-03: toast with the result when a review-page Apply finishes

**Effort:** S

## Goal
After Apply on the review page, when the run finishes, show a toast:
"Applied 12 of 99 — refused by certainty gate: 9; …". Warning tone when 0 applied, success
otherwise, error when the run failed.

## Steps
1. `web/src/components/review/lanes/useMetadataLane.ts` `followApplyOps`: `api.pollOperationV2`
   already resolves with the final `OperationV2`; read `progress_message` and run
   `parseApplyResult` / `describeApplyResult` from `web/src/utils/applyResult.ts`. Sum over
   several ops when a flush sent more than one. Respect `aliveRef` (no toast after unmount) and
   the existing bound timeout (no toast when the bound fired first).
2. Keep the existing "queued" toast.

## Acceptance
- Vitest: a lane test where the poll resolves with a 0-of-99 message shows a warning toast with
  the reasons; a failed op shows an error toast; unmount before resolve shows nothing.

## File ownership
`useMetadataLane.ts` and its tests. Another thread ("Make Review page refresh fast after
apply") may be editing this file: rebase carefully.
