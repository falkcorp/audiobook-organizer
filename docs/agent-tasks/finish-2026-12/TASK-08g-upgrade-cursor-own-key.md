<!-- file: docs/agent-tasks/finish-2026-12/TASK-08g-upgrade-cursor-own-key.md -->
<!-- guid: 9a26840e-9c5e-418c-9fe3-cc4549c6fc1e -->

# TASK-08g: give the metadata-upgrade sweep cursor its own key

**Model:** Haiku · **Priority:** P3 · **Effort:** XS · **Topic:** `upgrade-cursor-own-key`
**Depends on:** nothing (plan approved 2026-12-19). **Can run beside:** everything else in 08.

Plan: [`docs/plans/2026-12-side-records-to-core.md`](../../plans/2026-12-side-records-to-core.md).
Read it first, especially section 1 (inventory) and the owner decisions. The owner
approved the plan on 2026-12-19 (D1, D2 and D3: yes to all three). Start with the shared
start block in [README.md](README.md).

## Do

1. In `internal/metabatch/upgrade.go`, `upgradeCursorKey = "metabatch:metadata-upgrade-cursor"`
   is stored through `SaveOperationState` / `GetOperationState`, which prefix it with
   `taskstate:`. It is a cursor that outlives runs, not run state.
2. Add store methods `SaveMetadataUpgradeCursor([]byte)` / `GetMetadataUpgradeCursor()`
   writing the plain key `metaupgrade:cursor`. Declare the family in
   `internal/books/store/keyfamilies.go` like its neighbours.
3. In `upgrade.go`, read the new key. If it is missing, read the old one once through
   `GetOperationState(upgradeCursorKey)`, write it to the new key, and continue.
   Always write the new key.
4. Tests in `internal/metabatch`: cursor round-trip on the new key; an old-key-only
   store is read once and migrated.
