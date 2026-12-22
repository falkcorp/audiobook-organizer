### Fixed

- **A book kept twice under two names no longer shows twice its length.** When one folder
  holds the same whole-book file as `Title.m4b` and `Title - Author - read by Narrator.m4b`
  (or a `_copy1`), the book's length, size and Audiobookshelf track list now count it once,
  whatever track numbers the two records carry.
- **An M4B whose sound was cut short shows the length that plays.** The length was read from
  the movie header, which stays as long as the chapter list. It is now read from the sound
  track when the header runs more than a minute past it.
