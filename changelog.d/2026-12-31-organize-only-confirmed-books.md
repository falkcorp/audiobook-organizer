### Changed

#### Automatic organizing takes only books with confirmed metadata

The library is named after a book's title, author and series, and automatic
runs used whatever a new book had: often a folder name, or another book's
details. The organize after a scan, the scheduled and whole-library or folder
runs of `library.organize`, and the renames of bulk write-back, series
normalization and unattended applies now leave a book where it is until its
match was applied (`matched` or `audio_confirmed`) or a person set its title,
author or series. An automatic fill, a repair's lock and a `no_match` ruling do
not count. Tags are still written. A book whose edits cannot be read stays put.

- Organizing books a person picked is unchanged, and so is an explicit
  `organize: true` on an import. An import that only follows `auto_organize`
  answers `organize_skipped` with the reason instead of queuing a run.
- New books held this way are on the Review page as "needs metadata first". The
  next scan of their folder places them once they are confirmed, also after the
  first seven days in which a scan places a new book.
- `metadata:unconfirmed` and `metadata:confirmed` filter the Library by the same
  rule. Runs count held books as `needs_metadata`.

### Fixed

- The library copy made when a match is applied, and the organize step of a batch
  save, filed a book under "Unknown Author" and without its series when the book
  held them as ids only. Every organizer is now built with the store that looks
  them up. Both paths also refuse a second copy of a file another book already
  has in the library, as organizing does.
