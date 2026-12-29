### Fixed

- Writing a tag or a cover into some MP3 files silently removed other tags. Files that mark ordinary tags "discard when the tag is altered" lost those, for example the artist; an old-style people list was lost, and so was everything after an empty tag. They now stay. (issue 6027)
- A tag write that would still remove something it was not asked to change is refused, and the file stays as it was.
