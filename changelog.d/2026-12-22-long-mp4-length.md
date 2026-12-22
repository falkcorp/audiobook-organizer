### Fixed

- An M4B too long for its own length fields now gets its real length. Some
  writers store the length in a 32-bit field that overflows after 13.3 hours,
  and a 17.5-hour book was read as 4.3 hours. The length now comes from the
  sound track's sample table for such files; every other file is read as before.
