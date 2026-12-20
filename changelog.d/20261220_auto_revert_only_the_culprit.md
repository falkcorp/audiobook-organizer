### Fixed

- CI: the automatic revert of a red `main` now reverts only when it can name the one PR that broke it. Every commit since the last green run must belong to a single PR, and that green run must have actually run and passed every job that failed. Otherwise it files a `needs-fix-forward` report and reverts nothing. On 2026-12-20 it reverted the scan and apply fixes (#5476, #5475) for an Interface Width Ratchet failure neither caused, because the "green" commit it restored had skipped the ratchet.
