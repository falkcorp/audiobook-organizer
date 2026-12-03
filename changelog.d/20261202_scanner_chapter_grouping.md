### Fixed

#### Scanner: one folder of chapter files is no longer split into one book per file

`groupFilesIntoBooks` split a single book's folder into one book per file in
five measured shapes. The scan now groups them as one book:

- **Nested markers.** `metadata.ChapterGroupKey` strips only one trailing
  marker, so "Title Part 1, Chapter 01" and "Title Part 2, Chapter 01" keyed
  apart. The scanner now uses `ChapterGroupKeyNested`, which strips every
  trailing marker (numbers in the title are kept), and
  `ChapterPositionNested`, which reads them front to back, so Part 1's
  chapters sort before Part 2's. A multi-file detector group is re-ordered by
  these positions when every file has a distinct one, so a fully untagged
  nested folder no longer interleaves its parts. The fragment-consolidation
  repair keeps the plain key: with the nested one, a "Part 102-Chapter 2"
  set missing a track would leave the folder-set rule (which holds gaps) for
  the key-group path (which does not).
- **Bad durations.** A duration more than the file can hold (implied bitrate
  under 4 kbps, or more than twice what the row's own bitrate allows) is now
  unknown, not long (`store.DurationTooLongForFile`). A stored row of
  11,435 s for a 5.1 MB, 77 kbps file (really about 530 s) used to split its
  whole group.
- **One long file.** Untagged consolidation used to stand a whole same-key
  group per file when ANY member was over the threshold. The readable files
  now vote: the group is chapters when strictly more are short than long and
  no member is book-length (over two hours), so a whole book beside two short
  extras of its name still stays apart. The oversized-folder path, and an
  untagged group above the 250-file ceiling, keep "every file short",
  because a group proven there becomes one book with no file ceiling.
- **Volumes.** A same-key group numbered by part or disc markers
  ("Title Part01" … "Title Part07"), contiguous from 0 or 1, is one book
  whatever its length. It does not lift the 250-file ceiling.
- **Partly unreadable tags.** Untagged files whose (non-empty) chapter key a
  member of the folder's single album group carries now join that group
  instead of becoming a second book, but only when the joined set itself
  proves one book: three or more files that are a contiguous part/disc set
  or whose durations are chapters by the vote above. An author shelf of
  whole books with one tagged stays whole books, and so does a file new on
  disk beside an imported tagged book (a rescan would otherwise append it to
  that book). The book keeps the first tagged file as its path.
- **Chapter-titled files.** A folder whose every file opens with a
  contiguous leading index ("07 <chapter title>") or disc-track pair
  ("01-03 <chapter title>") is one book when its album tags do not disagree,
  at least half its files carry the album tag when any does, no playlist
  groups it, it holds 3 to 250 files and its median file is at most an hour.

Folders already imported as one book per file are not changed by a rescan:
their files are owned by several books and the grouped book is skipped. The
repair of those rows is a separate step.
