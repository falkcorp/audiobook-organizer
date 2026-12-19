### Changed

- Credits and the author index no longer hold iTunes books. A book with a file under
  `books/itunes/**` gets its author credit at create time and from
  `maintenance.credits-backfill` like any other book, with no `allow: ["itunes"]`
  opt-in (the key is still accepted and ignored so saved runs resume). The
  `held_itunes` and `itunes_database_only` classes are gone. This also closes a gap:
  with the opt-in, a Doctor Who / Big Finish / Torchwood file under `books/itunes/**`
  skipped the owner-manual path check and could be written.
