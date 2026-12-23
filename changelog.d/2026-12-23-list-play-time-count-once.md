### Fixed

#### The library list shows a doubled book at its real length

The library list and the `duration:` filter added up every file of a book, so a
book that holds its recording twice showed double its length while its own page
and Audiobookshelf showed it right. Both now sum only the files
`OwnFolderFiles` counts, the same rows as the stored length.
