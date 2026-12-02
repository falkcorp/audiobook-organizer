- [ ] **TODO-MANUAL-ONLY-LABELS-LIBRARY-FRANCHISES** The owner-manual skip reasons still say
      "Doctor Who / Big Finish / Torchwood" for a book held because of a library named by
      words alone (the Battlestar Galactica entry in `internal/franchise/library.go`). The
      matched value is always quoted in the detail, so a held book is identifiable, but the
      label is wrong for it. About 30 emitted string literals outside tests carry the label
      (`applygate.manualOnlyWhy`, the six reasons in `internal/repairs/guards.go`, the
      maintenance fixers' reasons and descriptions, `metabatch/upgrade.go`, the scheduler
      summary); the fix is one shared label derived from `franchise.DefaultLibraries()`
      and the three built-ins, used at every site, with the tests that match the old text
      updated together. Same task: decide whether the Battlestar spin-offs (Caprica,
      Blood & Chrome) need their own terms once the census is read, and whether the
      single-word terms "battlestar" and "galactica" are too wide for books outside the series.
