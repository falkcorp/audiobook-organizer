### Added

- Unattended metadata applies now accept a near miss: a match refused only by
  the audio transcription, title, author-folder or series-number checks applies
  when the author agrees, every title word is one the book already has and the
  length is within 1%. A match that could merge two entries stays held, and the
  dry run lists what was set aside under `gate.near_miss`.
