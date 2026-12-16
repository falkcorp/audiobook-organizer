### Added

#### Visibility controls in the web UI, and the web UI honours them

The owner gets a **Visibility** menu on each book page and in the Library's
selection toolbar: hide from others, show to others, mark explicit, mark not
explicit, or go back to Audible's explicit flag. The book page shows the
book's current state. Every other user gets a **Show explicit content**
switch on the Library page.

The web API now applies the same rule as the Audiobookshelf API: for anyone
but the owner, the library list, its count, search, and the author and series
book lists leave out hidden books (and explicit ones until the user opts in),
and every `/api/v1/audiobooks/:id/...` and `/api/v1/books/:id/...` route
answers 404 for such a book. The list cache is keyed per audience.

### Fixed

#### Book contract golden for the audience fields

`web/src/types/contract/testdata/database_book_core.json` gains the three
fields #5377 added to `BookCore`; the frontend type check failed on main
without it.
