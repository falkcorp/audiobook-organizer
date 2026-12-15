- [ ] **R3-NO-CATCHUP-PORT** Port the first-boot no-catch-up-storm check onto the
      frozen R2 store. `TestCutover_NoCatchUpStorm` went with M4 in R3-02b2, but
      `internal/books/r2store_fixture_test.go` already carries the scheduler clocks
      that scenario imported (window run 23:30 Tuesday 2030-03-05, db_optimize on,
      last weekly sweep 160 h before, metadata-refresh unclocked) so a port could keep
      its assertions: boot the fixture under `-tags schedparity` with the fake clock
      and check no kind fires before LastDue + every, and that the unclocked kind is
      seeded at the first poll. Add it back to `make test-schedparity`'s `-run` and
      `internal/arch/schedparity_runs_test.go`'s list.
