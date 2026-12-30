### Fixed

#### Renaming a file keeps every entry that uses it

An apply with rename, and "Save to files", moved a file and updated only the book being renamed. Another entry that named the same file (a linked import, a trashed copy, a book without file records) kept the old path, was not marked missing, and had nothing left to play. Every file record and book path that names a moved file, or the folder its files left, now follows it, also when the source goes to quarantine because the same audio already sits at the target. The rename is refused before anything moves while the owners cannot be looked up in full, which is the case for the first minutes after a restart. A follow-up write that fails fails the rename and is recorded for `maintenance.repoint-unrecorded-renames`. Entries left behind by earlier renames are not repaired. (#6119)
