<!-- file: docs/executive-summaries/2026-12-16-job-notices-executive-summary.md -->
<!-- guid: 239853d8-a187-44d8-b2f8-84f66ea85d22 -->

# Job progress and alerts

[Task controls](../specs/platform-core/05-tasks.md) · Merge pending

## Executive Summary

- Visible jobs record when work starts.
- Long runs report elapsed time each minute and counts when available.
- The last entry shows how the job ended.
- Automatic index builds and batch results now appear in the notification bell.
- Administrators can look up and cancel the hidden delivery service.

Local tests confirmed an index rebuild generated an alert and the delivery service restarted after cancellation.

## Job history

**What it was** — A job could run without writing anything in its history.

**Why it mattered** — A reader could mistake a quiet job for a stalled one and retry it.

**The fix** — The job runner records starts, periodic updates and outcomes. Automatic updates leave stall detection unchanged.

## Automatic alerts

**What it was** — Some automatic jobs appeared only in Activity.

**Why it mattered** — A failed rebuild could escape attention.

**The fix** — Index rebuilds and batch results follow the same bell settings as other library jobs.

## Delivery service

**What it was** — The delivery service runs outside the ordinary job list.

**Why it mattered** — An administrator looking at that list could miss the controls for restarting it.

**The fix** — The task guide explains how to find and cancel the run. A local test verifies that the existing schedule replaces it.
