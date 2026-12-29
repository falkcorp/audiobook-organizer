### Added

- "Always allow tag writes" in Settings: the background job "Write pending metadata" may then write changed book details into the audio files at any time, not only in the maintenance window.
- "Fix files that hold an old author or series" on the Repairs page lists the books whose audio files hold another author, narrator or series than the library. Applying it queues the chosen books for "Write pending metadata"; it writes no file itself.

### Changed

- "Write pending metadata" has no nightly limit any more. It writes until the maintenance window closes or nothing is left; one started by a person goes on until it is done. `pending_write_back_limit` now defaults to 0 (no limit); a stored value is kept.
- It does nothing on its own until a person has started it once, so an existing library's old edits are not written unasked after an update.
- It waits ten minutes after the last edit of a book, steps aside for library scans and other waiting jobs, skips a book someone is listening to and every book tagged `policy:no-writeback`, and stops itself for a day when the disk is full, a write would change the audio, or 20 books in a row fail.

- The tag `policy:no-writeback` now holds in every background job and bulk apply that writes changed details, not only in the bulk write-back: the book's details may change, its audio files are not renamed or tagged. An edit or write a person makes on that one book still goes ahead. The tag holds that book only; its version copies are written, each on its own, unless they list the same file.

### Fixed

- Renaming, merging or splitting off an author, narrator or series, and undoing it, now also changes the names in the audio files.
- A book whose files were left alone (files Deluge shares, for example) no longer counts as written. It is tried again after a day, then at longer intervals.
