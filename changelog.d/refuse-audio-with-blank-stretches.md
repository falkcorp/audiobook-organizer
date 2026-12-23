### Fixed

- The app no longer imports audio files that have a blank stretch where part of
  the sound never arrived, or copies them into the library. Such a file has its
  full size, tags and length, so it used to pass for a whole one. A scan skips it
  and looks again next time; a folder or file import says which file it is.
