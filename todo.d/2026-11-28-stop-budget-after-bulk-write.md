- [ ] **STOP-BUDGET-AFTER-BULK-WRITE** The first stop after a bulk write (the
      R2 cutover) can overrun the kernel's shutdown budget
      (`core.shutdown.budget`, 25 s, `core/kernel/supervisor.go`). A freshly
      bulk-written Pebble store is mostly compaction debt, and the store's
      close waits for a compaction that is still running.
      **Measured** (R3 shaped-store work, 2026-11-28, u0, #5067's tip
      a877900a3): an R2-shaped store at P1 scale (4.7 GB, 43.7M `opv2:log`
      keys, 584 API keys minted through core's Admin API, built in about
      8.3 min). Without a final compaction, first boot was ready in 9.6-10.0 s
      but stops took 2.3-27.2 s from run to run, and one stop failed with
      `kernel: logging close: context deadline exceeded`. With one full-range
      manual compaction at the end of the write, stops took 2.3-2.9 s over
      4 boots. On the R3 floor build the settled store stopped in 2.3 s and
      2.1 s.
      **Reproduce:** `scripts/r2corpus/gen_r2_shaped_store.py --no-settle`
      (on `agent/platform-core-r3-shaped-r2` until that PR merges) skips the
      final compaction and keeps the bulk load's debt. The CI job never passes
      it, and `scripts/tests/test_gen_r2_shaped_store.py` asserts that.
      **Stopgap in place (option b):** the R2 cutover runbook
      (`docs/system/r2-cutover-runbook.md`, Step 4) compacts the store as the
      cutover's last step, before anything stops the service. F3-07's
      prod-copy rehearsal carries a must-PASS (runbook precondition P7): after
      the cutover and that compaction, the first stop finishes inside the
      budget with a clean exit, measured. That check gates the R2 deploy.
      **Still open, a core design task** (deep/fable design agent once main is
      green and a slot frees):
      (a) give the store's close its own budget, separate from the kernel's
      shutdown budget, or have a stop cancel the running compaction; and
      decide what a deadline-exceeded logging close does to the durability
      claims a stop makes.
      (c) raise `core.shutdown.budget` (and the unit's `TimeoutStopSec` with
      it). This is only a stopgap: it moves the limit without bounding the
      wait.
      Done when (a) is designed and built, and a test stops an unsettled
      (`--no-settle`) store inside the budget with a clean exit.
