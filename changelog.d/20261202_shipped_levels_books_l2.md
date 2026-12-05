### Changed

- The cutover list's shipped-level pin now records books level 2 (the identity migration, M3) as shipped, so a later data step can no longer be added to level 2 and must raise a new level. Level 1 is unchanged. Two tests guard the pin: one holds it to exactly the shipped rows, one checks a step joining level 2 is refused.
