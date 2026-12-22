### Fixed

- **Measuring named books again now corrects small length errors too.** `duration-backfill`
  with `remeasure: true` used to skip a stored length that was off by 2% or less, which on a
  15-hour book is up to 18 minutes. It now corrects anything more than 5 seconds off. Ordinary
  runs keep the 2% limit.
