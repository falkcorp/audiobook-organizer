- [ ] **CANDIDATE-FETCH-OPS-EMPTY** `metabatch.CandidateFetchOps` lists runs only from the
      books `opv2:` families, which are empty on prod since M4, so `OnlyUnmatched`, Resume
      Review and the active-fetch guard see no candidate-fetch runs. Read core runs instead.
      Evidence: `docs/plans/2026-12-side-records-to-core.md` "Census (TASK-08a)" item 4.
      HANDOFF row 18k.
