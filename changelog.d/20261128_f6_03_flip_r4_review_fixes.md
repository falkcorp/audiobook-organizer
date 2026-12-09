### Changed

With authentication off, `GET /api/core/v1/events/topics` and the outbox consumers, dead-letter list, retry and discard routes are open to the auth-disabled principal, as HEAD's settings.manage routes were; the backlog purge still needs an interactive sign-in.

The outbox relay task is registered only when the tasks flip is on or a module registers an outbox handler, so core's executor (which owns the `audiobook_organizer.ops.*` metric families) is never built beside the old operations recorder. The books relocation follow-up (outbox consumer, `SetRelocationOutbox`) is wired only when both the identity and the tasks flips are on.

A module's own outbox consumer starts a kind whose `Start` names a scope no system actor can hold through `Permissions.SystemStart` (the one origin-based rule of the F5-18 tasks flip, admitted for the outbox relay's dispatch of the owner's own consumer); the kernel reads every consumer's kind from the frozen outbox and checks it at boot (P7), refusing an unregistered kind, another module's kind or a kind its owner cannot start. Nothing else honours the flag. `core.outbox.relay` is one of core's own task kinds (`app.CoreTaskKinds`), so an app's start co-requirement table gives it a row.
