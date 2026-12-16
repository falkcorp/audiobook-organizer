### Removed

#### R3: store methods only the legacy steps called

- With books' legacy steps gone (R3-02b3), six store methods had no caller:
  `SweepHollowOperationsV2` (step 62), `RepairJunctionBookIDs` (63),
  `MigrateOpsV2ToV3` (65), `StripLegacyPlanRows` (66), and the entity-index
  backfills `BackfillEntityIndex` / `BackfillCandidateEntityIndex` /
  `BackfillLabelEntityIndex` (64). They are deleted with the helpers only they
  used and their tests. The boot's ops-v3 reconcile, which shares the
  migration's batch code, stays.
