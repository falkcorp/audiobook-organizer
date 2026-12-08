- [ ] **STORAGE-KEYS** Plumb or retire the `core.storage.*` keys that nothing reads.
      `kernel.storageOptions` set only the path, the owners and a few build fields on
      `storage.OpenOptions` until `core.storage.max_batch_bytes` was wired (F5-18 D-d);
      these keys are still declared in `core/kernel/core_sections.go` (and listed in
      05-storage section 5S.7) with a default and, for most, a "hot-reload: yes" or an
      operator-settable value, but no code reads them: `cache_bytes`, `memtable_bytes`,
      `close_timeout`, `snapshot_max_age`, `sequence.lease`, `claims.mode` (the store
      is opened from `Config.StorageClaimsShadow`, which the app sets, not from the
      key), `checkpoint_dir`, `checkpoint.free_space_margin`, `migration.max_batch_bytes`,
      `migration.max_batch_ops`, `data_migration.chunk_bytes`, `data_migration.chunk_items`,
      `swap.intent_ttl` and `swap.keep_previous` (`backup.Options` has the fields and
      the kernel sets neither) and `swap.reset_hook_timeout` (read from
      `Config.ResetHookTimeout`, not the key). `core.index.reconcile.*` was not audited.
      The hazard in wiring any of them is the one `max_batch_bytes` had: **wiring a
      dead key makes whatever is stored there live.** An operator value set months ago
      (or written by a restore) that the binary ignored starts applying the day it is
      read, so before each is wired, read its value in every layer of the target
      deployment (as F3-07 did for `max_batch_bytes`), give it a floor and a ceiling in
      `Validate`, mark it `reload:"restart"` if storage reads it once, and fix the
      spec's "hot-reload" column, which is wrong for every one of these that storage
      reads at open. Retire a key nobody needs instead of wiring it.
- [ ] **RESULT-GUARD** Books side of the result limit (F5-18 d3 and d4): the books task
      shell passes `rc.ResultLimit()` to the job context (`maintenance.WithResultLimit`)
      and `resultGuard.max()` reads it, falling back to `resultMaxBytes` when `ok` is
      false. It needs the F2a guards branch, which is not on main, so it lands with that
      branch's re-cut. The cells: a fake host with a 4 MiB limit reaches the job context,
      and a ~6 MiB result fails `ErrResultTooLarge` naming 4194304.
- [ ] **CANCELED-ERROR** Whoever first puts a core run's `error` on a wire must not read
      "error set" as "failed". A canceled run now keeps the Error text its body returned
      (and, when its end was held, the held text), where before it was empty. No core route
      carries a run's error today (`tasks.RunPayload` has no error key, so `GET /runs`, the
      stream and the shell's `TaskRunWire` cannot show it, and `operationsStore.tsx` and
      `web/src/components/activity/taskRunRow.ts` read state, not error), so nothing renders
      a canceled run's text as a failure yet. The first consumer that adds one branches on
      state and reason, as core's own code does.
