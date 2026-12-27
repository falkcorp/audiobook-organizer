### Fixed

- A library scan no longer adds a second copy of the book to a book when the
  copy was encoded anew and is a few seconds longer or shorter, or when it is
  one part again under a name without its number. Such files are held back and
  listed.
- A new file in the library folder that is a listed book by name, author and
  length, up to 1% off, is held back instead of becoming a second book.
- A book whose path is its folder keeps that path when another book's files lie
  in the folder too. A scan used to replace it with the first file.
