- [ ] **R2-SHAPED-STRIP-NOT-EXERCISED** The production-shaped R2 gate's measured
      upgrade boot (`TestShapedR2Identity_Mint`, #5108) does not exercise
      config.yaml's gap-fill strip. The boot records it as
      `upgrade_boot.gap_fill_strip.exercised: false`, `boot_time.json` lists it
      under `not_exercised`, and the generator's summary prints
      "strip not exercised". The strip writes only when the latest
      pre-migration checkpoint holds config.yaml byte for byte
      (`checkpointGuard`, `internal/books/config_strip_boot.go`), and the
      fixture `internal/books/testdata/r2store` has no checkpoint at all:
      - `r2StoreKept` (`r2store_gen_test.go`) drops the checkpoint pointer and
        the checkpoint the R2 build's upgrade took;
      - this build takes no checkpoint of its own on the fixture, because its
        migration plan there is empty. The fixture is post-M3: books level 2,
        `books.identity-cutover` done with a report, and M4 to M6 as topped-up
        done records.
      Production's copy is in the staged shape instead (books level 1, M2 and M8
      done, M3 pending; written by v0.232.1-rc on 2026-11-22). On that shape the
      deploy boot has a plan, takes a checkpoint holding config.yaml, and then
      runs the strip and M3's preflight. The fix is a fixture in that staged
      shape: the generator boots the R2 build with M3 withheld, as v0.232.1-rc
      did. A raw rewrite of the dm records can't produce it, because M3's
      output is already in the store. The identity stage then grows books'
      legacy identity rows for M3 to migrate inside the measured boot, where
      today it mints into core's `c/auth/`. Once the strip runs, assert
      `exercised: true`, put anything it writes in `shapedR2StageWritten` with
      its code citation, and change `TestShapedR2RunStrip_Fixture`, which pins
      today's refusal.
