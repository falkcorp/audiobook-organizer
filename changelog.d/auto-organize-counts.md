### Fixed

#### Post-scan organization reports what happened to submitted books

Scan summaries separate filtered and held books from attempted moves. A confirmed
occupied segment now leaves a durable conflict for review after a clean rollback.
Unreadable files, mixed failures and incomplete rollback still report errors.
