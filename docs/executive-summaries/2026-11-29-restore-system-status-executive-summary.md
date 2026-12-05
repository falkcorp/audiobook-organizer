<!-- file: docs/executive-summaries/2026-11-29-restore-system-status-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: 3f9b2d71-8c4e-4a65-b07d-e1a6c58f2d94 -->
<!-- last-edited: 2026-11-29 -->

# Restoring a backup now checks every account, including ones marked "system"

**Date:** 29 November 2026. One pull request: the fix branch for the restore
system-status checks. The merge commit is added when it merges.

## Executive Summary

- The program has one built-in account, the system account. Nobody signs in
  with it. It only marks changes the program makes by itself, so it has a
  special "system" state that never allows a sign-in.
- After a backup is restored, the program checks every account so that the
  backup cannot bring back an old password or re-open an account that was
  closed since the backup was taken.
- The program recognised the system account by its state instead of by its
  identity. That left a gap in those checks for accounts in the "system" state.
  Startup also never checked that the system account itself was still in the
  right state.
- Now only the real system account is treated as the system account. When a
  restore has nothing to check accounts against, any other account that comes
  back in the "system" state is closed and its password removed. So is any
  account that exists only in the backup. If an administrator opens such an
  account again, its owner must set a new password first.
- After every restore and at every start-up, the system account goes back to
  its "system" state with no password. The first-administrator setup screen
  also stays closed while any other account exists, whatever its state.
- Restores that do have something to check against keep the rules they had.
  Those rules now apply to every ordinary account.
- Nothing changes in everyday use. If this ever affected an installation, the
  only sign would be accounts the restore closed: an administrator opens each
  one again and its owner sets a new password.
