### Fixed

#### New books keep the description inside their audio file

Scans and imports read a file's title, author and narrator but left out its
description, so a new book showed none until someone applied a metadata match.
A book without a description now gets the one its file holds. Text that is cut
off, a ripper's note or iTunes volume data is not used, and a description from
a metadata match or an edit is never replaced. The MP4 tag reader now also
reads the two description tags (`desc` and `ldes`) it used to skip.

#### A match fills over "not specified"

A narrator or publisher holding the AI's words for a missing value ("not
specified", "Publisher name not found") now counts as empty when a match fills
a book's blank details, and new books no longer get the second kind.
