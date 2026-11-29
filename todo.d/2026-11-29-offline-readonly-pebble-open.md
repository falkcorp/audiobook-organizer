- [ ] **F4-08-RO-OPEN** Offline read-only commands take no Pebble LOCK.
      A command declared `ReadOnly` (`app.Command.ReadOnly`) must not take the
      Pebble LOCK or write anything. The kernel's read-only offline open does
      pass `ReadOnly` through to Pebble (`core/kernel/offline.go` ->
      `core/storage/boot.go` -> `core/internal/pebble/engine.go`), but Pebble v2
      still takes the directory lock when `ReadOnly` is set: without a supplied
      `Options.Lock`, `Open` calls `LockDirectory`, which opens the LOCK file
      read-write and creates it. So the command fails on a read-only
      filesystem: `storage cutover-blockers list` on a real `.zfs/snapshot`
      mount refused with `pebble: open <db>/LOCK: read-only file system`. The
      fix supplies an `Options.Lock` (or takes a lock-free path) that keeps the
      refusal next to a live server (the held store): dropping the LOCK must
      not drop that refusal. It needs: a cell on a store with an unflushed WAL
      (a read-only open cannot replay it into a flush); a table cell showing
      every read-write command still takes the lock; and a cell showing the
      read-only open still refuses while a server holds the store.
