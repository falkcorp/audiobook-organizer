### Fixed

#### CI on `main` is green again

Checks and tests that earlier merges left red now pass: status-line tests that
predate the "complete: ..." run summary, the Users page and Review end-to-end
lists, unreachable functions, wide interfaces, and the layering, logging and
settings ratchets. A Live fixer run whose restore offer cannot be encoded now
keeps its counts and restore point instead of storing an empty result.

#### A rare 25-minute hang in the executor's fake-clock tests

A run's ledger lock is now a channel, so a writer waiting on a holder that is
backing off no longer stops the test clock. Production behaviour is unchanged.
