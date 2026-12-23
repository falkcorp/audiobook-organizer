### Fixed

- "Fill missing book details from Audible" fills narrator, publisher, release
  year, ISBN, abridged mark and Audible length only when the book's length is
  within 5% of Audible's. A bigger gap usually means another recording of the
  same book, which would have given old Discworld recordings the new ones'
  narrators. The result counts what it held back.
- It also skips a subtitle that only repeats the title or names the series and
  number.
