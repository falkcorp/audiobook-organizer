### Fixed

- Deluge path update: a torrent move that fails for a transient reason (a
  refused or reset connection, a timeout, a 5xx page from a proxy in front of
  the Web UI, a temporary DNS failure) is retried up to three times with a
  doubling wait, while a refusal Deluge itself reports is not retried. A move
  that still fails now fails the run instead of being logged and skipped, so a
  torrent left behind its book is visible. The move is bound to the run's
  context (new `Client.MoveStorageContext`), so a hung Deluge call ends with
  the run instead of outliving it.
