### Fixed

#### Other jobs get a turn while the library scan drains its backlog

Each scan batch queued the next one at normal priority, so it always started
ahead of low-priority jobs waiting on the same books, such as the credits
backfill, and those jobs waited until the whole backlog was done. The next
batch now queues at low priority, so jobs that were already waiting run first.
