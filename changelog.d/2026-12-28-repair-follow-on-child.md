### Changed

- The metadata search that the "author-named series" and "scan title revert" repairs start when they finish is now a child of the repair run: it shows under it, runs for the same person, and is canceled with it if the repair is canceled while the search waits. The maintenance plugin can no longer start jobs any other way (`OpEnqueuer` is gone).
