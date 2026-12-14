### Fixed

- The prerelease workflow failed to start after release tracks landed: its
  bleeding-edge call to `release-channels.yml` did not grant the
  `issues: write` permission that workflow's core-checkpoint job asks for.
