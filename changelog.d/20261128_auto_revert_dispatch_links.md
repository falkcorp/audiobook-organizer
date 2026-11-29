### Fixed

- CI: a manual run of the automatic revert no longer links an older commit's CI run in the issue or the revert message when it decides on main's newest commit or on a commit you named, and it refuses outright to re-run or revert when GitHub's run list is missing the run's id or commit, instead of relying on the later command to fail.
