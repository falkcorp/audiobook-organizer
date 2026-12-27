### Fixed

- A library scan now waits with a folder while new audio files in it are still arriving. When Deluge moves a finished download to another disk, the copy takes a while, and a scan could read half a file as a book. The folder is read once its new files have been left alone for an hour, and the run's summary counts it. A folder you import by hand is still read at once.
