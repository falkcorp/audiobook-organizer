<!-- file: docs/executive-summaries/2026-12-15-r3-upgrade-floor-executive-summary.md -->
<!-- guid: 834df56d-a759-41db-8156-21f4be32eeb4 -->

# The one-time upgrade code is retired (R3 upgrade floor)

**Date:** 15 December 2026. This is the main step of the third and last stage
("R3") of the move onto the shared platform core.

## Executive Summary

- The R2 release (v0.233.0) carried a large amount of code whose only job was
  to convert the old data layout to the new one, once. Every server has now run
  it, so this change deletes it: about 70,000 lines.
- In its place the organizer has an "upgrade floor". It will only start on
  data that has been through v0.233.0's conversion. Data that has not is
  refused before anything is written, with a message that says to install
  v0.233.0 first. A brand-new install starts at the new layout and is not
  affected.
- Nothing changes for people using the library, the web app or the phone apps.

## What was fixed along the way

- **Backups of a new install now carry the right version marker.** A store
  created fresh by this release (or by R2) wrote an old-format marker into its
  own data, even though the file beside it said "new format". A backup or
  checkpoint carries only the data, so an old build could have opened it and
  misread it. New installs now write the correct marker. The production server
  is an upgraded install and was not affected.
- Several test suites that only worked against the old data layout were moved
  onto a fresh install, so they keep checking sign-in, owner protection and
  the Cloudflare guest list. Two of them had been silently calling the real
  Cloudflare service in some test environments; they now always use the
  stand-in.

## What is left

- Done 2026-12-16 (R3-02b3): the 66 legacy upgrade steps themselves are
  deleted, along with the storage machinery that ran them. No store the floor
  lets in needs them. Next, the rest of R3: the operations-state cleanup
  (R3-02c), the service registry (R3-05), the dead-package deletions (R3-01),
  the legacy file clean-up (R3-03) and the release note (R3-04).
- A rehearsal on a copy of production before deploy, to confirm production
  has finished every conversion step the floor checks.
