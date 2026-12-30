### Added

#### The files API says what each introduction is

`GET /audiobooks/:id/files` now returns `intro_parse` for a file with a stored
transcript: whether the clip is a title announcement, a chapter or part marker,
credits or narration, and the title, author, narrator, publisher and numbers read
from it. A row with no stored classification is classified as it is read, so
`maintenance.reparse-file-intros` never has to rewrite the library for a reader.

### Fixed

#### "Last fingerprinted" no longer moves when something else is written

A book's last-fingerprinted time was the newest change to any of its file rows, so
storing an introduction or a track number moved it. Each file now records when its
fingerprint was computed (`fingerprinted_at`). A fingerprint from before this change
keeps the time it showed until its row's next write, which then freezes it.

### Changed

#### The introduction jobs no longer copy the whole file list

Transcribing, clearing and re-parsing file introductions each copied every file row
in the library (about 460 MB) to pick their work. They now walk the rows in place and
keep only what the choice needs. The database fallback behind that walk also decodes
one row at a time, without its fingerprint, instead of loading them all.
