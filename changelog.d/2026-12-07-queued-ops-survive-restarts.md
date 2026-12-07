### Fixed

#### A queued operation is no longer dropped because the service restarted while it waited

An operation that was still waiting in the queue when the service stopped is now left in the queue at the next start, whatever the operation's restart policy, and runs under its own ID. Before, every queued row went through the policy meant for interrupted work: an operation that drops on restart was dropped before it ever ran, one that re-queues was re-inserted under a new ID, and one that resumes had its restart count raised. Three restarts while it waited then tripped the infinite-restart guard (`resume_count=3`, `high_water_progress=0`) and force-dropped it. That is how a queued `dedupe-book-file-rows` run was lost on 2026-12-06. Only a restart that interrupts a running operation counts toward the guard now.
