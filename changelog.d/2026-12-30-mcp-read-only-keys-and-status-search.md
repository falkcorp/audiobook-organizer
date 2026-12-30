### Fixed

- An API key with only `library.view` (the "AI, read only" preset) can no longer mark books through
  the AI endpoint; it is offered no tool that changes anything.
- Lists and counts filtered by reading status, progress or last played read your reading records
  once instead of once per book in the library, which took seconds on a busy disk.
- Searches such as `read_status:finished` now find every matching book. In a library of more than
  10,000 books they only looked at the first 10,000.
