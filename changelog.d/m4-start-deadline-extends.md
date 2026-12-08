### Fixed

- The tasks cutover asks the service manager for more start time while it
  reconciles the old job records and scans the old job rows, and after each
  piece of a large job it writes. Before, those phases ran silently, and a
  2026-12-07 rehearsal went 258 seconds of the 300-second start limit
  without a request, so a slower machine could have had the upgrade killed.
