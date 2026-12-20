<!-- file: docs/executive-summaries/2026-12-20-itunes-backend-executive-summary.md -->
<!-- guid: 5ede90c9-23fc-45d5-8ff5-1418b2d6f547 -->

# Retiring the iTunes integration

[Removal plan](../plans/2026-12-remove-itunes.md)

## Executive Summary

- The organizer no longer imports books or playlists from iTunes.
- Listening positions no longer sync with iTunes.
- Retired repairs can no longer change the library.
- Past jobs remain identifiable in the operation history.
- Audio files and existing iTunes identifiers stay in place. The tools for recovering missing copies remain available.

## Library access

**What it was** — The server could read an iTunes library, import tracks and playlists, and share the library file for download.

**Why it mattered** — Scripts could still start an import after the controls disappeared from the settings page.

**The fix** — The server no longer accepts those requests or reads the library for diagnostic reports.

## Background jobs

**What it was** — Scheduled jobs synchronized playback and repaired iTunes paths and track groupings.

**Why it mattered** — Old jobs could still change books after users stopped using the integration. Removing their names entirely could also make past runs hard to identify.

**The fix** — The organizer recognizes retired jobs in history and no longer starts them. Existing safeguards still protect books whose only copy may be in the iTunes folder.
