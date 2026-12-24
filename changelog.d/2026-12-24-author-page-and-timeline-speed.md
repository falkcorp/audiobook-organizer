### Fixed

- `GET /api/v1/authors/:id` no longer builds the counts of every author to answer for one (#5877). With no cached author list it took 1.1-1.8 s, and 115 s when it started before the in-memory index was published after a restart. It now works the row out from the author's own books (`AuthorSeriesService.AuthorWithCounts`), with the list's own counting and visibility rules.
- `GET /api/core/v1/tasks/timeline` no longer decodes every stored run on every call (#5877; median 3.7 s in production, polled all day). A window is read through the done and state indexes (`tasks.TimelineLister`). Runs hidden from the caller no longer use up its limit: it used to filter the newest 1,000 runs of any kind, so a busy background kind could push visible runs out of the window.
