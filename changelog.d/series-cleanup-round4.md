### Fixed

- The series name cleanup no longer treats several rows at the same number as
  proof ("Fahrenheit 451" twice is one book filed twice, not book 451 of
  "Fahrenheit"); only a series holding books, or one at a different number,
  vouches for a strip. A name whose base is the title of its own book ("Blood
  Music 2" holding "Blood Music") and every bracketed number ("Catalyst Gate
  (7)") are flagged for review in the bulk pass instead of being merged. A
  rename onto a name another author's series already has is flagged. "Paradox
  P.I. 3" keeps its final period, and "Season 2" and "Kushiel's 06" are left
  alone.
- The Preview run of the series name cleanup now really keeps its plan as the
  run's result (the round-3 change missed it), and each plan line names the
  series id.
