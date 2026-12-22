### Fixed

- An MP3 made by joining several MP3s end to end now gets its real length. Each
  part keeps its own length header, and the length was read from the first one,
  so a 14-hour book could be stored as 7 hours. Such a file is recognised from
  its first few KB and its audio frames are counted; every other file is read as
  before. When a joined file cannot be measured in time its length stays unknown
  instead of being stored wrong.
