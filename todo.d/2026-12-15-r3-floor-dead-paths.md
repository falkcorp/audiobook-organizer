- [ ] **R3-CHILD-MODE-DEAD** Child mode (`Isolate: true`, `RunOperationRunner` in
      `cmd/`) cannot run anything since the R3 upgrade floor: every store that
      opens has its identity cutover done, so `refuseChildOverIdentityStore`
      refuses it. No operation sets `Isolate: true` today, so nothing breaks.
      Owner decides: delete child mode and its tests, or give the child core
      identity so it can run operations again.
- [ ] **R3-CUTOVER-BLOCKERS-DEAD** `storage cutover-blockers` has no store it can
      work on in this build since the R3 upgrade floor: a pre-flip store is
      refused at open (install v0.233.0 first) and a flipped one has nothing to
      list. Pinned by `TestCutoverBlockers_OnAPreFlipServedStore_RefusedByTheUpgradeFloor`.
      Owner decides: delete the R2 deploy-day wrappers (`deploy/owner/cutover-blockers-*.sh`,
      `scripts/cutover_blockers_offhost.py`, the rollback_helper/Makefile paths),
      and whether core keeps the generic command (05-storage §5S.3.6) for a future
      cutover or drops it.
