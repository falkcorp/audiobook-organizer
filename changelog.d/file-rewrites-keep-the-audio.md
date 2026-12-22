### Fixed

- Repairing a malformed M4B, and converting a book to M4B, no longer accept a
  new file that lost audio. ffmpeg exits successfully when it could read or
  decode only part of its input, so the app could replace a book with a shorter
  one. The new file's audio is now compared with the original's and the original
  is kept when any is missing. A file whose audio is already damaged is no
  longer repackaged, which gave it a clean index and hid the damage.
