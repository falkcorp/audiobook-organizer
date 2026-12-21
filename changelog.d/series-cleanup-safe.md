### Fixed

- The series name cleanup ("Series Name Normalization") no longer damages
  real series. A dry run on the live library showed it would have cut real
  titles ("From a Buick 8" into "From a Buick" #8), read ranges and counts
  as book numbers ("Heir of Novron 20-65" as #65), turned file tags like
  "Audio 01" and "chap-01" into series, and created about 240 duplicate
  series beside ones that already existed. Now a name keeps its number when
  it holds a second number, reads "N of M", or uses track-style numbering
  like "001". File and edition tags ("Audio", "chap", "Unabridged Part 1")
  are left alone. A renamed series merges into an existing series of the
  same name and author. In this bulk cleanup, a lone unpadded number is
  only stripped when another series of the same author backs it up. Names
  it skips are listed for review.

### Added

- The series name cleanup has a dry run (`{"dry_run": true}`). It lists
  every rename, merge and flag it would make and writes nothing.
