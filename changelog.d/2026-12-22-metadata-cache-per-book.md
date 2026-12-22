### Changed

#### Metadata fetches no longer hold up maintenance jobs

A running metadata fetch (candidate fetch, stale refetch, identification,
bulk metadata fetch) used to keep almost every maintenance job waiting in
the queue for its whole run, even when the two touched different books.
Each fetch now locks only the book it is working on, so a maintenance job
waits only when it needs that same book. The answers saved from the metadata
providers, which several books can share, are now tracked on their own, so
two fetches still take turns there. The cleanup of old cached results also
locks one book at a time now.
