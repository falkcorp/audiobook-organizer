### Fixed

#### Caches of closed pull requests are deleted again

The workflow that deleted them ran on the pull request `closed` event, and GitHub
refused to start every one of its 751 runs since December 6, so those caches stayed
until they pushed newer ones out. Main's cache cleanup job now deletes them after
each push, and the workflow that never ran is gone.
