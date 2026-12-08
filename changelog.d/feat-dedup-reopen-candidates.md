### Added

- `POST /api/v1/dedup/candidates/reopen` sets listed dismissed dedup candidates back to pending, whoever dismissed them. `bulk-reject/revert` only undoes a bulk dismiss that still has its undo record, so pairs dismissed one at a time or by the 2026-07-18 exact-triage purge had no way back. It removes the `not_dup` label each dismissal left (and returns it), keeps other labels, and refuses pinned manual candidates.
