<!-- file: docs/executive-summaries/2026-12-13-f7-09-flip-executive-summary.md -->
<!-- guid: 70f9b11b-0511-476d-8137-938640070664 -->

# Connected services move onto the shared platform core (draft, not deployed)

**Date:** 13 December 2026. One draft pull request, #5319. It is not merged and
not deployed. It must pass a rehearsal on a copy of the production data first.

## Executive Summary

- The organizer talks to many outside services: the book information sources
  (Audible, Open Library, Google Books and others), the AI services, the Deluge
  download client and the notification webhooks. Each used to be set up and
  handled by the organizer's own older code. Each is now an "integration" run
  by the shared platform core, the same core that already handles sign-in,
  backups and background tasks.
- On the first start of the new version, a one-time conversion step copies
  every existing setting across:
  - each source, AI service, webhook and folder keeps its name and identity;
  - stored passwords and keys are carried, and nothing has to be typed in
    again unless its address has changed;
  - Google Books daily limits are carried as well. A check during this final
    stage found they had been left behind, and that is now fixed.
- The library's search index and the list of watched import folders also move
  to the core. The search index is rebuilt once after the upgrade, and searches
  answer again when the rebuild finishes.
- The upgrade is one-way. An older version refuses to start on upgraded data and
  changes nothing. Going back means restoring the backup taken before the
  upgrade.

## What people will notice

- **Passwords and keys for connected services** are set on each service's own
  settings card, not in the general settings form. The general form refuses
  them with a message saying where they go.
- **A failing book source is paused after 5 failures in a row**, where before a
  single server error paused it. Releasing a paused source works as before
  from the throttle panel.
- **Adding or removing an import folder** needs a signed-in administrator.
- **The folder picker** shows only folders inside the library and the import
  folders. Three things it used to do are missing:
  - In the "Import Audiobook File" window, a file cannot be picked from the
    list. Its path can still be typed in.
  - Excluded folders are not marked.
  - Disk space is not shown.

  A proposed fix is waiting on an owner decision.
- **AI scans** report "not available" when no AI service is set up for author
  review and discovery, rather than starting and failing.

## Before it ships

The pull request stays on hold until the rehearsal on a copy of the production
data passes. The rehearsal checks that:

- every service, AI job, webhook rule and folder came across with its
  identity;
- no book source is left with invalid settings;
- the library is served, and search works again after the rebuild;
- an older version refuses the upgraded data;
- restoring the backup brings back the data as it was before the upgrade.
