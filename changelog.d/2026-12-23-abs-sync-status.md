### Changed

#### abs-sync task package: status checked against the code

`docs/agent-tasks/abs-sync/README.md` now has a status table that checks each of the twelve Audiobookshelf sync tasks against the current code, tests and merged PRs. Eleven are done. DRM detection shipped and was later removed as unused, and wiring it back in waits on an owner decision. The README also records why the remaining bookmark gap needs a store change: bookmarks on a book merged as a slice of another land at the wrong time. It drops the stale "awaiting re-run" note and the old rule asking for version and last-edited header lines.
