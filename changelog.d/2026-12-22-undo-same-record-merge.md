### Fixed

#### Undoing a metadata apply also undoes the merge it caused

Applying metadata that another copy of the book already carries marks one copy
as merged into the other. That merge had no change history, so "undo last
apply" put the fields back and left the copy merged away. The merge is now
recorded on every book it touches. Undo works from the applied book, from the
kept book, and from the merge row in a book's metadata history. A merge whose
history cannot be recorded is put back at once. Merges made before this change
still have no history and cannot be undone this way.

#### The kept copy of a merge takes the better metadata

The kept copy is still chosen by its audio (in the library, better format, more
files), and the better metadata now breaks a tie. Its empty or placeholder
fields are filled from the copies merged into it, series and author included.
Real values and locked fields are never changed. Two applies of the same record
at once can no longer merge each copy into the other, and nothing is merged
into a book that is in the trash or already merged away.
