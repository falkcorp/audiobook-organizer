### Fixed

- `maintenance.stale-merge-marks` holds two kinds of book it would have cleared: a piece of a longer book that is in the trash, and a book with a second listed copy that no mark or version group joins to it (found by track lengths, or by length and title). It also stops holding a book whose file is within 256 KB of its recorded size, which is what a tag write leaves behind. Such a row is marked for review instead. A file that differs by more is now held as `files_not_as_recorded`, not as having no playable audio.
