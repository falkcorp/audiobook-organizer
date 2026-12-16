### Fixed

- Cancelling a job from the operations bell now says what happened: a toast reports the cancel was accepted (or that a queued job was cancelled outright), or shows the server's reason when it was refused. The bell reloads right away instead of waiting for the next poll, and a job that is still stopping after its cancel shows "Stopping…" in place of a second Cancel button. Before, the bell swallowed the server's answer and showed core's `stopping` state as plain running, so a cancel looked like it did nothing.
