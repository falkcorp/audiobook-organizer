### Fixed

- "Fix wrong file checksums" holds back a file whose recorded size is far from
  the size on disk, or whose book has another file with the same checksum. Such a
  record may point at the wrong audio, and its recorded size helps to find the
  right file.
