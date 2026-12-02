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
- [ ] **TODO-CATALOG-MANUAL-ONLY-STALE-LIBRARY** `catalog.BuildEntry` stores `ManualOnly`
      on each catalog entry at harvest time, so entries harvested before the library list
      shipped carry `false` for a library named by words alone; the local catalog stage
      tags a candidate from that stored flag. The gate's own candidate checks read only the
      candidate's title, first series, publisher and author, so a product that names the
      library only in its subtitle or a later series passes the catalog stage until the
      entries are re-harvested. Recompute the flag for existing entries (or re-harvest) and
      have the gate read every series membership of the candidate.
