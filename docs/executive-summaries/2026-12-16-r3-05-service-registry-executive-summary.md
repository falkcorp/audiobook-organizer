<!-- file: docs/executive-summaries/2026-12-16-r3-05-service-registry-executive-summary.md -->
<!-- guid: b2061b4c-8781-48eb-bf6a-bb687d474bd1 -->

# The server's service registry is gone (R3-05)

**Date:** 16 December 2026. Part of the third and last stage ("R3") of the
move onto the shared platform core.

## Executive Summary

- When the server starts, it builds about thirty internal services (the
  duplicate finder, the metadata fetcher, the iTunes link, the activity log
  and so on). Until now a small home-made "registry" decided the order they
  were built, started and stopped in, by working it out from a list of names
  at every start.
- That registry is deleted. The server now builds its services in one plain,
  written-out sequence, so the order is visible in the code and checked by the
  compiler instead of being worked out at run time. A wrong name or a missing
  dependency used to show up only as a crash on start; now it cannot be
  written.
- The order itself did not change: a new test pins it to the order the
  registry used, for building, starting and stopping.
- Nothing changes for people using the library, the web app or the phone apps.

## What was fixed along the way

- On a server started without a database path (only tests do this), the
  cache-statistics recorder was handed an "empty" store that still looked
  present, and would have crashed the first time it ran, five minutes after
  start. It is now handed nothing and stays off, as intended.

## What is left

- R3-05b: move the server's construction out of the module's registration
  step into its start step, so registering the module does no work.
- The rest of R3: the dead-package deletions (R3-01), the legacy file
  clean-up (R3-03) and the release note (R3-04).
