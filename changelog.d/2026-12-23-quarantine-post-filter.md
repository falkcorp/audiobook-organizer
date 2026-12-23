### Fixed

- A search with no other filter no longer returns a short page, or counts
  quarantined books in the total, when some of its hits are quarantined. The
  same holds for the list fallback used when the store cannot filter itself.
  Such a search now reads up to the 10,000-hit window before paging, so past
  that many hits its total is a lower bound.
