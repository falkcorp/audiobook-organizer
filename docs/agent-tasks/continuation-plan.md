<!-- file: docs/agent-tasks/continuation-plan.md -->
<!-- guid: 85098c76-5217-4f37-a528-c037a1ef9aaa -->

# Continue the 11 remaining handoff rows

## Goal and scope

Start with 6b. Save eligible metadata before tag writes and renames while holding scans for the entire job. Change internal/server/{batch_apply_op,batch_apply_one,books_t7_deps}.go (batch writer only), internal/metafetch/apply_preview.go, related tests, docs/agent-tasks/HANDOFF.md and a changelog.d fragment.

## Ordered steps

1. Start from refreshed main. Add tests for phase ordering, refused books, collisions, resume and the scan hold.
2. Separate preflight from file work. Reserve rename targets atomically before saving, release failed reservations and preserve or reconstruct reservations across resume. Keep cover downloads in phase one.
3. Checkpoint remaining saves and owed file writes together. Distinguish empty lists from absent fields. Announce saved counts, then run bounded writes under the file gate. Preserve pending markers on timeout or cancellation. Keep summary parsing compatible.
4. Verify and submit one PR per row. Check main CI after each merge before advancing.
5. Follow the file ownership lists in docs/agent-tasks for 6c review notifications, 6d nightly sweep, 7 logging, 8 missing folders, 9 scanner noise, 10 SetSetting cleanup, 11 web shell, 12 scheduler regression, 12a chapter guards and audio hash design, then 13 SDK migration design only.

## Verification and rollback

Run focused server and metafetch tests including race checks, summary parser tests and affected architecture guards. For subsequent rows run each task's acceptance tests and applicable Go or web gates. Verify route, enqueue and parent tables when affected. Revert an affected PR through a corrective branch, preserving saved metadata and outstanding write-back markers. Check queued checkpoints for compatibility before rollback.
