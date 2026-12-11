### Fixed

- CI: `TestRunAll_CancelDuringWaitReturnsContextError` cancels once the child is checkpointed instead of after a fixed 20 ms sleep, which raced the enqueue under `-race`.
