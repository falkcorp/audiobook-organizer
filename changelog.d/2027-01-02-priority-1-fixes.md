### Fixed

#### Priority 1 file, tag and length fixes

- A tag write that took longer than its time limit but landed was counted as
  failed, and a large book could be given up on while it was being written. The
  batch save, pending write and batch apply jobs now allow 30 minutes per book
  and report that they are alive while they write. A write is recorded when
  every file was written (#6150).
- Writing tags to an MP4 file could drop a value TagLib does not carry over.
  The write now compares the file's tag list before and after, and refuses a
  write that would lose one (#6148).
- TagLib cannot open a file over 2 GiB. Such a write now fails with that reason
  instead of falling back to a command-line tool. Every tag write is
  checked on the temporary copy, before it replaces the file, so a failed write
  leaves the file as it was (#6130).
- Recording a file's new hash or size recomputed the book's length from its file
  records and could replace a right length with a wrong one. A size change now
  keeps the length. The duration job gained `onlyDisagreeing`, which measures
  again the books whose length and file records disagree (#6149).
- Quarantine, the version swap and the late-files pass moved files that another
  book uses, leaving that book with a dead path. They now refuse, before
  anything is written (#6119).
- A matched book that gets no library copy because the library already holds the
  same file under another book now says so, and names that book, in the batch
  result and in the book's activity. The pair goes on the duplicates list
  (#6173).
- The number in a series is also written as `SERIES-PART`, the name
  Audiobookshelf's scanner reads, next to `SERIES_INDEX`. Clearing one clears
  both. Files written before get it with the next tag write they need for
  another reason; no file is rewritten for it alone (#6186).
