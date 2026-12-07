### Changed

- The progress-reporter contract that work loops write to moved out of the old
  operations registry into its own small package (`internal/opreport`), and
  every loop now calls the shared work-item runner (`taskkit.RunItems`)
  directly. This is a step in removing the old task engine after the tasks
  flip; nothing a user sees changes.

### Removed

- The old engine's per-item operator pause wait. Its pause and resume routes
  were already gone with the tasks flip, so nothing could set it any more.
