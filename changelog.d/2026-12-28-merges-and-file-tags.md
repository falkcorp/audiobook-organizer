### Fixed

#### Merges fill empty text, undo the exact author and keep chapters

- Merging duplicate books now also fills a text field that holds an empty value, not only a missing one: the narrator, description, publisher, language, ids and cover. A field the owner locked blank stays blank.
- Undoing an author merge, an author-to-narrator change, a title-as-author relink or a merge that carried an author puts back the name each book displayed, also when it differed from the linked author's name. Rows written before this change still go back to the linked author.
- A library copy made by a background metadata run keeps the chapters of its source.

#### More edits reach the audio files

- Clearing a series number, a release year or a print year removes it from the files. Clearing a genre puts back the "Audiobook" genre that files without one get.
- Emptying the Year box on a book's page now clears the year; it used to come back.
- Changing only the genre now writes it to the files.
- An undo that changes only author or narrator credits now rewrites the names in the files.
- Version-linked copies lose a cleared narrator, genre or year too.
- Tag names stored for M4B files keep their "©" (artist, album, narrator). Rules that read stored tags no longer skip those files.
