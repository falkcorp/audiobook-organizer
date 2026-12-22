### Fixed

- Audiobookshelf apps no longer show chapters left over from before a book was
  combined, split or restored. A stored chapter list is served only when it
  matches the book's current files; otherwise the app gets one chapter per file,
  starting exactly where each file starts.
- Files with no track number now play in the order people read their names
  ("Chapter 2" before "Chapter 10"), in the apps, in the library, when the server
  numbers the tracks, and when it joins them into one m4b.
- Joining a multi-disc book into one m4b no longer mixes the discs together.
- Audiobookshelf apps now get a book's subtitle, its abridged flag and half-number
  series positions such as 1.5, and a series lists 1.5 between 1 and 2.
- The apps' Series tab and series filter no longer list series with no books.
