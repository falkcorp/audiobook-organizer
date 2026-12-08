### Fixed

- `core/internal/executor`: `TestYieldHold_NamesQueuedAndFoldsUnderTheQueuedRule` waits for the hold's log line instead of reading it once. `holdEnd` stores the hold under the lock and logs after unlocking, so a loaded `-race` runner could read the log before the line existed (seen on PR #5288's core shard).
