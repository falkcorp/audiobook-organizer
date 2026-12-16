### Fixed

#### Activity page loads fast again on a library with many jobs

To decide which rows a caller may see, the activity page read the record of
every job behind every row, on every load and every few-second poll of the
source counts. With 12,000+ batch-metadata jobs on a page that was a 28-second
digest load and a 5-second sources poll. Facts about a job that never change
(it is not a Repairs job; a core run's kind) are now remembered across
requests, core is asked once per run kind per request instead of once per run,
and the sources counts are cached per caller for the store's usual five
minutes instead of never.
