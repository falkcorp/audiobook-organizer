### Fixed

#### Duplicates no longer suggest keeping a fragment

When one copy in a duplicate pair has lost at least half of its files and holds clearly less audio than the other, the pair is held for a manual pick and left out of bulk merges. The card used to suggest the fragment when it was a single m4b. The reason text now describes each side instead of saying both are what only one is, and the card no longer shows a second, conflicting suggestion.

#### Review queue counts

The Repairs count no longer stays one short after a slow read. Counting the strongest duplicate pairs decodes only those pairs, in parallel.
