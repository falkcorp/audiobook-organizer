### Fixed

#### A numbered folder is titled by its name, not its number or author

A scan of a folder like `23 - The Example` titled the book `23`, and one like
`Writer, Ann - SHORT 01 - Night Falls` titled it `Writer, Ann`. A number in
front of a name is now read as the book's place in its series, and the artist
tag tells which part of the folder name is the author, in either name order.
When the folder gives only a number or the author, the name comes from the album
tag its files share. A series that was only guessed from the album and repeats
the book's title is no longer stored. Books already imported keep their titles.
Fixes #5995.
