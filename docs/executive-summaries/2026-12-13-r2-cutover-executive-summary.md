<!-- file: docs/executive-summaries/2026-12-13-r2-cutover-executive-summary.md -->
<!-- guid: 5e6ba7f6-5783-446d-9199-b1c8a08ce236 -->

# The organizer finishes moving onto the shared platform core (R2)

**Date:** 13 December 2026. This closes the second of three planned stages
("R2"). The last two moves, connected services and the updater, are in pull
request #5324. They passed a rehearsal on a copy of the production data, and
they go live with the next deploy.

## Executive Summary

- Over the past few weeks the organizer has handed its basic plumbing to a
  shared "platform core", one piece at a time. Each piece went live on its own,
  after a rehearsal on a copy of the real library:
  - settings and stored passwords (22 November);
  - sign-in, users, API keys and roles (2 December);
  - background tasks and their schedules (8 December);
  - live updates in the browser, plus backups, health checks and server
    metrics (December);
  - connected services (book information sources, AI, Deluge, webhooks), the
    search index and the updater (#5324, next deploy).
- Your library, your books and your phone apps carry on as before. The phone
  apps that speak the Audiobookshelf protocol were the one thing promised not
  to change, and a test suite checks that promise on every change.
- Every move is one-way. An older version refuses to start on upgraded data
  and changes nothing. Going back means restoring the copy taken just before
  the upgrade. That loses everything done since, and it brings back any
  password or key that was changed or revoked after the upgrade. So when
  something goes wrong, the plan is to fix it in place, and to restore only
  when that is not possible.

## What changed for people using it

- Everyone signed in to the web app once more after the sign-in move. Open
  invite links had to be sent again.
- Webhook receivers switched to the core's message format. The sign-in
  provider settings did not change.
- Some server metric names changed, and the shipped dashboards and alert rules
  changed with them.
- With sign-in turned off, the pages that manage passwords, keys, sessions,
  backups and updates now refuse to work; turn sign-in on to use them.
- The updater now runs as a background task on the core. Production installs
  updates through the deploy pipeline, because the service cannot replace its
  own program file there.

## What is left

- Deploy #5324, then cut the R2 release from exactly the deployed version.
  There are no "release candidate" tags any more: production runs the newest
  rehearsed build, and the release is cut from it.
- Export the encryption keyring to a safe place off the server after that
  deploy, as the runbook says.
- The third stage (R3) removes old code paths and brings in the new web app
  shell. It starts after the R2 release.

The owner's step-by-step procedure is
[docs/system/r2-cutover-runbook.md](../system/r2-cutover-runbook.md).
