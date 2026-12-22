### Fixed

- Automatic duplicate merges trusted the recorded hashes and lengths, so a book
  could be merged into a copy whose files were gone or had been replaced by other
  audio. Every file of both books must now be on disk at its recorded size, or the
  pair waits for a person.

### Changed

- `dedup.auto_merge_enabled` now defaults to off. A saved setting is kept.
