### Added

- The "Add missing covers from Audible" job is now "Fill missing book details
  from Audible" (`books.metafetch.audible-fill`). For every book with an
  Audible ID it fills the blank cover, narrator, publisher, language, release
  year, series number, ISBN, description, genre, subtitle, abridged mark and
  Audible length in one lookup. It never replaces a value or a locked field,
  and it refuses a record that disagrees with the book's title, author or
  length. The preview counts how many books lack each field. `fields` limits a
  run, for example to `cover_url`.
- The ASIN job now fills those same details on each book it gives an Audible
  ID. Before, the book kept its blank fields until someone applied a match.
