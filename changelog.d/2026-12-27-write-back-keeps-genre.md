### Fixed

#### Writing tags no longer replaces every genre with "Audiobook"

Each tag write put the genre "Audiobook" into the file, over a real genre the
file already had and in spite of the genres stored on the book. A write now
puts the book's stored genres into the file. For a book with none, the file
keeps its own genre, and "Audiobook" goes only into a file that has no genre.
Linked library copies follow the same rule, and both tag previews show it.
