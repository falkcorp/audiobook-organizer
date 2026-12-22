### Fixed

#### Tag writes no longer publish a damaged file

- TagLib reports success even when the disk refuses part of a save, so a full disk or an I/O error during a tag write could replace a good file with one whose audio was cut short or shifted away from its index. `fileops.WriteTagsSafe`, which every tag and cover write goes through, now syncs the tagged copy to disk and compares its audio with the original's before the rename (MP4, MP3, FLAC, WAV, Ogg). A copy that differs is thrown away and the original stays as it was (`ErrAudioChanged`).
- An M4B whose index already points away from its audio is no longer tagged; the write fails with `ErrAudioDamaged` and names the file.
