### Fixed

- A book in two files ("Part 1" and "Part 2", or two discs) is imported as one book. Before,
  such sets needed at least three files.
- Chapters whose album tag is their own title ("Chapter 1", "01 - Title") are imported as one
  book instead of one book per chapter. Numbered novels stay separate books.
- "CD 2" and "read by ..." are no longer stored as titles. A narrator named in the file name
  is stored as the narrator.
- A book whose files are named after its chapters is titled after its folder, not after its
  first chapter.
