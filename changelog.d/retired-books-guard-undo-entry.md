### Fixed

#### The retired-book write check knows the undo's write-back mark

An undo of author or narrator credits marks its book for a tag write. That write landed in parallel with the check that lists every book write that may reach a retired book, so the check failed on `main`. It is now listed as an undo.
