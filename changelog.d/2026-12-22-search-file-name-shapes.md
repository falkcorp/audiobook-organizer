### Fixed

#### Metadata search — file-name shapes no longer hide the book's name

Whole books came back with "nothing found" because the search asked catalogs for the file's name
instead of the book's. The search now reads underscores as spaces
(`The_Halcyon_System_Book_03_001`), a series slot in parentheses (`Just Physical (The Hollywood
Series #3)`), a file code in front (`EV01 Dies the Fire`), a track number behind a position, and
`Author - Title - 01`, which used to be searched as "01". A title ending in a zero-padded number is
also asked without it, and such an answer is kept only when its runtime is within 2% of the book's.

Saved candidates stay valid; only a saved "nothing found" for one of these titles is asked again.
The apply rules are unchanged, and so is how imports read names.
