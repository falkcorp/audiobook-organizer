### Fixed

- `TestRetiredFetch_StaleListDropsRetiredBooks` no longer fails in loaded nightly shards: it reads the stale selection before the request enqueues the refetch that makes the row fresh.
