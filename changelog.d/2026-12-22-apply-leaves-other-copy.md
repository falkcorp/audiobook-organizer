### Fixed

#### Applying metadata to a book no longer renames its other copy

Applying metadata to a book in a protected folder (an import or iTunes path)
renamed the files of its library copy, which is a separate book and can hold
other audio. So did "Save to Files". Both now leave the copy's files where they
are and only write tags to them, and the apply
preview shows no rename for such a book. A write-back that skipped the rename
says so (`rename_skipped`, with the reason) instead of reporting files renamed.
To rename the copy, organize it or apply metadata to it directly.
