### Fixed

#### Durations of another version's files were 1000 times too short

On the book page, expanding a version other than the one being viewed divided
each file's duration by 1000, although `/audiobooks/{id}/files` reports
seconds. Both version rows now use one conversion. The same endpoint now also
repairs a legacy millisecond value when reading it, as `/segments` already did.
