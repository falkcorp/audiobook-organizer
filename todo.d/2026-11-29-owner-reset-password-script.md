- [ ] **F4-08-OWNER-RESET** An owner script and `make` target for the post-flip `users reset-password` fallback.
      The R2 runbook's Step 4 sign-in check falls back to the offline
      `users reset-password`, run as the service user on the stopped store
      once the RC's boot has run its migrations. No owner script under
      `deploy/owner/` and no `make` target runs it, so the runbook tells the
      owner to ask the agents, against its rule 1 (no raw `sudo`). It needs a
      `~/aorg-owner/` script and a Mac-side `make` target in the shape of
      `cutover-blockers-apply`: refuse unless the unit is `inactive`, run as
      the service user through the rollback helpers, never print the new
      password to a log.
      The runbook has the owner check sign-in before the compaction, and a
      failed sign-in stops there: the script's own stop is the uncompacted
      first stop, so the agents decide when it runs.
