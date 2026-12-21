### Changed

- Repairs fixers now lock only the books each row touches (plus their version-group members) instead of the whole library, so all 26 `books.repairs.*` kinds can run beside the scan and other jobs. A write to a book the row did not lock is refused and the row is retried later, never half-applied. If a re-plan finds more books, the row re-locks the larger set once; a second growth skips the row as changed since plan. (row 31a)
