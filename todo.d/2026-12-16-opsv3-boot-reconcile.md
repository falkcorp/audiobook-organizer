- [ ] **OPSV3-BOOT-RECONCILE** `PebbleStore.ReconcileOpsV3WithV2` (rebuild the
      opv3 records a rolled-back binary left stale) has no production caller.
      Its one caller was the standalone opener `InitializeStoreWith`, which
      only the operation-runner child still used, and both were deleted with
      child mode. The serve boot has not run it since the kernel took over the
      open. Decide whether serve should run it after the migrations and before
      the registry's boot resume (and how that fits 05-PR16's mirror-off
      change), or delete it and its tests.
