### Changed

- A scan now keeps the plain ASIN tag that many ripped files carry (`ASIN`, `AUDIBLE_ASIN`) as evidence for the metadata search. It never replaces the ASIN a book already has; before, files read by the fallback tag reader could do that.
