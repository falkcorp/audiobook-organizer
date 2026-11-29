### Fixed

- `backfill-merge-undo-pointers` and `bulk-deluge-import` list every failed item in their run Result, so a run whose Result (with its error text) would pass core's run-record limit now fails with a named error (`ErrResultTooLarge`) that gives the totals and says where the full list is, and saves no Result. Before, core refused the whole run record and left the run unfinished with only a log line. Test cells measure the worst realistic Result for each job against the limit.
