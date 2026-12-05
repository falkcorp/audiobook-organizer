### Fixed

- Pressing "Run Maintenance Now" while maintenance is already queued or running no longer starts a second full pass. The page now says "maintenance is already running" and when it started (or when it was queued, if it has not started yet), and nothing new is queued.
- The nightly maintenance window can no longer start twice on the same night. The night is now marked as taken before the run is queued, so a manual run and the nightly check cannot both slip through; if queuing fails, the mark is taken back and the next check (a minute later) tries again, and if the mark cannot be saved nothing is queued and the next check tries again.
- Fixed a rare timing problem between the "Run Maintenance Now" button and the nightly check, where the maintenance date was read and written at the same moment by both. At worst it could start a second full maintenance pass.
- Fixed a separate rare timing problem, found while checking the same code, between the task list and task registration at startup. In rare cases it could have crashed the server.
