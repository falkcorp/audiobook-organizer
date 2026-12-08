### Added

- The "Transcribe file intros" task takes an optional `book_ids` list that
  confines a run (preview or live) to those books' files, so a fresh import
  batch can be transcribed without walking the whole library. Files elsewhere
  with the same bytes still donate their stored result. An empty list, or
  `book_ids` together with `clear_run_id`, is refused.
