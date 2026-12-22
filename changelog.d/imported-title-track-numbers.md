### Fixed

#### Imports — books no longer named after their track number

A file tagged "03 - Book name" was imported as a book with that whole title.
The app writes such tags itself when it numbers the files of a multi-file book,
so a file read back on its own picked the number up again. The library scan and
the manual file and folder imports now drop a track number in front of a title
(`metadata.ImportedTitle`), and a rescan no longer puts back a number that was
removed. Titles with a number of their own ("1984", "11/22/63", "96 Hours") are
unchanged. A single file that looks like one chapter (under 30 minutes, or
beside files named the same but for their digits) keeps its number, so chapters
of one book are not mistaken for versions of each other.

The junk-title repair also recognises three more prefixes: "[03] Title",
"(76/85) Title" and "049-132 Title".
