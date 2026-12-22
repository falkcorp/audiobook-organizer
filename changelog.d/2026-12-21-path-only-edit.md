### Fixed

#### Correcting only a book's path no longer rewrites its audio tags

Sending just a new `file_path` for a book with several authors or narrators
also wrote their names into the audio file. A path-only edit now changes the
library record and nothing else.
