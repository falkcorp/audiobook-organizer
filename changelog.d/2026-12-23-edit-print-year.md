### Fixed

- Saving a book through `PUT /audiobooks/:id` now sets its print year, the year
  used in the default folder name. It was ignored before while the request
  reported success. `null` or `0` clears it.
