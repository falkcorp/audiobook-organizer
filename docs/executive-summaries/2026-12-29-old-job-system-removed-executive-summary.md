<!-- file: docs/executive-summaries/2026-12-29-old-job-system-removed-executive-summary.md -->
<!-- guid: 15f4f98f-d7ed-4970-b778-b952330d5c4b -->

# The old job system is gone

Issue: [#5933](https://github.com/falkcorp/audiobook-organizer/issues/5933). Plan:
[`2026-12-retire-head-job-system.md`](../plans/2026-12-retire-head-job-system.md), 12 steps,
PRs #5968 to #5998 and the one that adds this file.

## Executive summary

- Scans, metadata fetches, merges and repairs are now all started, run and recorded by one job
  system. The older one, about 65,000 lines, is deleted.
- Files that a library scan renames can be put back again with undo. That had stopped working.
- A real "remove duplicate series" request now removes them, instead of only listing them.
- Metadata fetches filtered by "read" or "unread" work again.
- The report cleanup no longer touches jobs that are still running.
- The "Clear Stale" button is gone, because it no longer did anything.
- One gap is left: a repair row that only the owner may apply can't be applied yet.

## One job system

**What it was** — When jobs moved to the shared platform in v0.233.0, the code of the first job
system stayed beside it. New jobs passed through both, and some screens still looked in the old
records, where no new job is written.

**Why it mattered** — Anything that looked in the old place found nothing and said nothing. That
is how undo for scan renames, some alerts and the activity filter stopped working unnoticed.

**The fix** — Every job starts directly on the shared platform, every screen reads its records,
and the old engine, plugin kit, records and start-up check are deleted.

## Undo for scan renames

**What it was** — The list of files a scan renamed was looked up under the old job records.

**Why it mattered** — A wrong rename by a scan could not be reversed from the app.

**The fix** — The renames are recorded and looked up under the job that made them.

## Upgrades

**What it was** — The old record code also served installations that had never run v0.233.0.

**Why it mattered** — Deleting it must not lose the job history of such an installation.

**The fix** — The app already refuses to start on a database that old, before it writes anything,
and says which version to install first. No database change was needed.

## What is left

Repair rows marked "owner only" can't be applied until the platform passes the owner's identity to
the job. Two jobs that both write file records still run one after the other, never side by side.
