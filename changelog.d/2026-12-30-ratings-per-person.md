### Changed

#### Everyone has their own ratings

A book used to have one set of stars and one note, shared by everyone, and only
people who may edit books could change it. Now each person has their own, viewers
included, and nobody sees another person's. Ratings follow a book through merges,
their undo and account merges. Searches and dynamic playlists on
`user_rating_overall`, `user_rating_story` and `user_rating_performance` use the
stars of whoever is looking. The reading history download has them too.

The ratings given before this are shown to nobody until an administrator runs the
repair "Copy old shared ratings to the owner" once.

### Added

#### AI apps can rate books

`rate_books` gives up to 50 books the person's own stars and note. `get_book`,
`find_books` and `my_reading` show them.
