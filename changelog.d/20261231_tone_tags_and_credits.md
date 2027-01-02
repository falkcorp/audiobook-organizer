### Fixed

- The series, number, publisher, language and ASIN that Libation and tone keep in
  an .m4b file are read, and so are the file's own narrator and publisher tags.
- A file without a narrator tag no longer takes its series or title as the
  narrator when that stands in the artist tag. The composer tag is read instead
  where it names people other than the author.
- A folder such as "1993 - Author - Title [48k 23;45;11 489MB]" with untagged
  files gives the title and the author, not its whole name as the title.
- A composer is not taken for the narrator when it is written "Last, First",
  names a company, or is known in the library as an author rather than a narrator.
- A number tag on an omnibus or box set is no longer taken for its series number.
- A scan no longer replaces a place in a series such as "1-3" or "4, Part 1" with
  a single number, and gives an omnibus or box set none.
- A file whose only tags are technical (the encoder, the track number) is named
  by its folder, as one without tags is.
- An untagged file named only for its series takes its folder's name as the title
  when that says more.
- A series number that an MP3's own text tag ends with a NUL character is read.
- The folder above an untagged book is no longer taken for its author when it is
  named for a series. An author with more books outside a series of their own name
  than others have in it stays the author.
