<!-- file: docs/executive-summaries/2026-12-08-backups-on-core-executive-summary.md -->
<!-- version: 1.0.0 -->
<!-- guid: c91726df-c069-4335-8ea6-ac7e5a61c973 -->
<!-- last-edited: 2026-12-08 -->

# Backups move onto the shared platform core (draft, not deployed)

**Date:** 8 December 2026. One draft pull request, stacked on PR #5288. It
replaces draft PR #5030. It is not merged and not deployed.

## Executive Summary

- Backups used to be made, listed and restored by the organizer's own older
  code. They are now handled by the shared platform core, the same one that
  already runs sign-in and background tasks.
- The Backups page in Settings works as before, with two visible differences.
  Creating a backup starts it in the background, and the backup shows up in the
  list when it finishes. Restoring a backup prepares it, and the server then
  restarts to apply it.
- The automatic safety backup before files are organized now goes through the
  core too. It is still skipped when a recent backup exists (within 6 hours).
- Restores keep their safeguards. Only the owner can restore, and until an
  owner is set a restore can only be done on the server itself. Older backups
  made before this change can still be restored.
- Before this can be deployed, it needs a rehearsal on a copy of the
  production data to check that existing backups are listed and restore
  cleanly. Health checks and metrics have not moved to the core yet.
