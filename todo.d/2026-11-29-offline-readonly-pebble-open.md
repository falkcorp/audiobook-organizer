- [ ] **F4-08-RO-OPEN** Offline read-only commands open Pebble read-only (no LOCK).
      A command declared `ReadOnly` (`app.Command.ReadOnly`) must not take the
      Pebble LOCK or write anything. Today the kernel's read-only offline open
      still opens Pebble read-write, so it fails on a read-only filesystem:
      `storage cutover-blockers list` on a real `.zfs/snapshot` mount refused
      with `pebble: open <db>/LOCK: read-only file system`. The follow-up PR,
      after the deploy, opens Pebble with `ReadOnly`. It needs: a cell on a
      store with an unflushed WAL (a read-only open cannot replay it into a
      flush); a table cell showing every read-write command still opens
      read-write; and a check that the refusal next to a live server (the held
      store) is kept, since dropping the LOCK must not drop that refusal.
