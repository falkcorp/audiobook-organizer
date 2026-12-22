### Fixed

- Folder groups compare the files' original names before calling two of them copies, so different chapters that were renamed to one title (`Cobra.mp3`, `Cobra_copy1.mp3`) are no longer reported as the same track twice.
- Chapters renamed that way are put in the order of their original track numbers when they are combined; the number in `_copy3` was being read as track 3.
- The suggested title and card of a folder group no longer change from one scan to the next, and a `_copy` mark is never part of the title.
