### Security

- A book hidden from others could still be named to a user who is not the owner, by lists that
  never asked who was reading. These now leave it out: the metadata export, works, narrators and
  tags, version lists, trash and quarantine, merge history, chapter review, waiting file and scan
  work, activity, job history, results, logs, live job events and the dashboard's recent jobs, and
  the diagnostics download. A review card or split-book suggestion that holds a hidden book answers
  "not found" by id too. `TestNoReadNamesAHiddenBook` asks every GET route of the web API as a
  user who is not the owner, so a new list that forgets the rule fails.
- A plan row's text and an item's error on `/api/core/v1` task runs are blank for a caller without
  `core:users.view`, as a run's own error already was.

### Fixed

- Splitting or converting a hidden, shared or explicit book, or finding another version of it in a
  scan, makes entries with the same visibility instead of entries everyone sees.
- Hiding, sharing or marking a book takes effect on the next request. The web lists and the
  Audiobookshelf lists kept naming it for up to 5 minutes, and an open Audiobookshelf playback
  session kept streaming it for up to 24 hours.
