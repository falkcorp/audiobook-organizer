### Fixed

- Tag writes to MP3 files whose track number or year is just zero ("0/0", "0000") go through again. The safety check took the dropped zero for a lost tag and refused the whole write. A real number is still protected (issue #6132).
