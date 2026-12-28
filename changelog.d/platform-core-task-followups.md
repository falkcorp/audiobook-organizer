### Fixed

#### A crash during a full dedup run no longer starts the same step twice

`books.dedup.run-all` recorded the job it was waiting on, but that record could
stay in memory for up to 30 seconds. A hard stop in that window made the resumed
run start a second copy of the step. The record is now written before the wait
begins.

#### The exact store count shows progress and no longer holds old files open

`core.storage.census` counted the whole store through one iterator and reported
nothing until it ended, so old table files stayed on disk for the whole pass and a
stuck count was only stopped after 12 hours. It now reports the keys counted so
far, reopens its iterator every 30 seconds, and is stopped after 15 minutes
without progress.
