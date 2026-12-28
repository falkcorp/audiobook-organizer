### Fixed

#### One damaged dead letter no longer blocks the outbox's dead-letter tools

A dead letter whose stored row could not be decoded ended the list at that row,
and could be neither retried nor discarded. A stray key among a consumer's dead
letters made every retry and discard for that consumer fail. The list now shows a
damaged letter with the error `unreadable`, stray keys are skipped, and a damaged
letter can be discarded. Retrying one answers 409 and says to discard it.

### Changed

#### Retrying or discarding dead letters no longer rescans all of them

Each retry or discard recounted every stored dead letter. It now reads the
per-consumer counters. The relay still checks the counters against the letters
every 15 seconds.
