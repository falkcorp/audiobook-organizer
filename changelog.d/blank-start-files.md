### Fixed

- Opening a book whose audio file starts blank no longer hangs. The app searched
  such a file for tags byte by byte, which took minutes for a large one.
- The check for blank stretches also finds an MP3 that is missing only its start.
