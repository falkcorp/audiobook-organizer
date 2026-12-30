### Fixed

- Tag writes to MP3 files with an empty comment tag go through again. The safety check took the empty comment's disappearance for a lost tag and refused the whole write. A comment with text is still protected, also beside an empty one (issue #6127).
