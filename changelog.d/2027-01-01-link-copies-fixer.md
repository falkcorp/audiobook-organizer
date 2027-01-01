### Added

#### Link copies of the same book

New fixer `maintenance.link-copies` in the "Fix versions" group. A book that was
imported twice gets a version group per copy, so Audiobookshelf lists it twice,
and a matched copy's details cannot reach the other one. The fixer puts the
copies into one version group and keeps the best copy listed, or the one
somebody listened to. Nothing is merged, trashed or moved.

Copies with identical files are low risk. Copies with the same title, author and
length (within 1%) are for review. Held and never written: different ASINs or
volume numbers, a "not duplicates" verdict, shared file records, a merged mark,
another book in one of the groups, or listening progress on more than one copy.
It is off by default in a group run.
