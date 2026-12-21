### Fixed

- Metadata matches now show the series name and the book's number in the
  series as two separate fields everywhere you apply them. A provider that
  sends "Mistborn, Book 3" as the series name used to show up that way in
  the apply dialogs and the review page, with no separate book number to
  tick or untick; the number is now split out into the Series Position
  field, using the same rules the apply already used when writing. Matches
  cached before this change are split when they are read. The phone Apply
  screen compares Series and Book # on their own rows.
