### Fixed

#### A book no longer loses its file to an identical file of another book

When a rename would put a book's file where an identical file of another book already was,
the app moved the first book's file into the `.failed/_collisions` folder and marked it
missing. That book then had nothing left to play, even when the other book was in the trash.
The rename is now refused, both files stay where they are, and the reason is recorded.
