### Fixed

#### Duplicate checks after an import or a rename survive a restart

The duplicate check of a newly imported, scanned or renamed book ran in a goroutine started on the spot, one per book and with no limit. The import and rename ones were not waited for at shutdown, and any check a restart cut off was never run again. The book is now put on a queue the dedup engine keeps in the database (`dedup_check_pending:` rows, `internal/dedup/check_queue.go`). The server works the queue with at most four checks at a time, waits for the running ones when it stops, and takes up what is left at the next start. Imports and renames still never wait for a check. A book whose check ends the process three times is given up with an error in the log.

#### `dedup.on_import_via_scheduler` no longer drops every check

With this setting on, each check was sent in a shape its job does not read, so the job system refused all of them and only a warning was logged. The setting is off by default.
