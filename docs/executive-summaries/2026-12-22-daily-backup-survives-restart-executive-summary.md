<!-- file: docs/executive-summaries/2026-12-22-daily-backup-survives-restart-executive-summary.md -->
<!-- guid: 3afb6563-d586-45ab-a132-e6a322e129f3 -->

# The daily database backup survives a restart, and a missed one is no longer silent

## Executive summary

- When the app restarts during its daily full database backup, the backup now starts again by
  itself instead of being skipped until the next day.
- If no backup has succeeded for over a day, admins see a warning on every page and in the
  phone app until one does.
- Restarting many times cannot fill the disk with half-made backups.

## Before

**What it was** — The daily backup takes about 40 minutes. A restart in that time threw it
away, and the app counted that day as done.

**Why it mattered** — Updates restarted the app during the backup on two evenings in a row, so
for two days there was no new full copy of the database. Nothing in the app said so.

## What changed

- **It runs again:** an interrupted backup starts over after the restart. If the copy was already
  written, the app only finishes checking it.
- **It cleans up first:** leftovers of an interrupted backup are removed before a new one starts.
- **It warns:** the message appears about 27 hours after the last good backup and goes away by
  itself when one succeeds.

## What is left

- The weekly check of older backups is still skipped when a restart interrupts it.
