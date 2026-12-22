### Fixed

- Editing a book made of several files now writes the edit into each of its
  files. The edit used to be written to the book's folder, which failed, so none
  of the files got it (#5592). An edit of the series, language, description,
  ISBN or ASIN, which was never written to any file, now is. An edit that
  changes nothing a tag holds, such as the path, still writes no file.
- A bulk edit now writes the changed books' files, in one "Batch Save to Files"
  job. It used to change the library only, and nothing wrote the files later.
  Undoing a single field, and the bulk metadata update, now mark the book for
  the nightly write-back too.
- Two books whose files share one folder no longer write their tags into each
  other's files. A book with one file record writes that file only; a book with
  no file records leaves alone the files another book records.
- Saving tags to selected files of a book keeps each file's own track number,
  and a selection that matches no file is an error.
- A linked copy that is a folder no longer keeps its book on the nightly
  write-back list for ever.
