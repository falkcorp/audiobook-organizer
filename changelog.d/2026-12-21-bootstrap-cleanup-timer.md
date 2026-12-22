### Fixed

#### An old API key's cleanup no longer deletes a newer key

The `server-bootstrap` skill deletes `.claude/.api-token` 8 hours after a run.
The timer of an earlier run also deleted a key that a later run had written, so
every worktree lost its access early. A timer now removes only its own key.
