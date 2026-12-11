### Fixed

- CI: `TestRunAll_CancelDuringWaitReturnsContextError` cancels once the child is checkpointed instead of after a fixed 20 ms sleep, which raced the enqueue under `-race`.
- CI: `TestFenceRevokedWhileWritingRefusesEveryLaterWrite` sets its "revoked" flag after the revoke returns, not before, so writes that finish in the gap no longer count as late writes.
