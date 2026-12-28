### Fixed

#### Writing tags no longer leaves a book's series out of its files

For a file without a series tag, the app guesses the series from the album or
title. When the guess matched the book, a tag write took the series for already
stored and left it out, while replacing the album it was guessed from. The same
could happen to the series number, title, author and narrator. A write now
checks that the file really holds the tag.
