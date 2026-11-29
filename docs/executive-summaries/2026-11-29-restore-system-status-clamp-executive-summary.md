<!-- file: docs/executive-summaries/2026-11-29-restore-system-status-clamp-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: 3f9b2d71-8c4e-4a65-b07d-e1a6c58f2d94 -->
<!-- last-edited: 2026-11-29 -->

# A restored backup can no longer bring back a password through the system account rules

**Date:** 29 November 2026. One pull request: the fix branch for the restore system-status checks. The merge commit is added when it merges.

## Executive Summary

- The program has one built-in account, the system account. Nobody signs in
  with it: it only marks changes the program makes by itself, so it has a
  special "system" state that never allows a sign-in.
- After a backup is restored, the program checks every account against the
  journal of security changes and against the accounts that were there just
  before the restore. These checks stop a backup from bringing back an old
  password, re-opening a closed account, or keeping a password nobody on this
  installation chose.
- The checks skipped any account in the "system" state, on either side of the
  restore. They should have skipped only the real system account. A backup
  that put an ordinary account in that state got that account past the
  checks, and a later restore could then switch it back with the backup's
  password still in place. The system account itself could also come back
  from a backup in a normal state with a password, and nothing put it back.
- Now only the real system account gets the special treatment. When a restore
  has no journal to check against, an ordinary account that comes back in the
  "system" state is closed and its password removed. So is an account that
  existed only in the backup. If an administrator opens such an account again,
  its owner must set a new password first. After every restore and at every
  start-up, the system account goes back to its "system" state with no
  password.
- Restores that do have a journal to check against keep the rules they had.
  Those rules now apply to every ordinary account, whatever state it is in.
- Nothing changes in everyday use. An installation hit by this would only see
  it on accounts the restore closed: an administrator opens each one again and
  its owner sets a new password.
