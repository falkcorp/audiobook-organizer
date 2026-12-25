### Fixed

#### Books of several files no longer stay marked for a rescan for good

A book of several files that was marked for a rescan kept its mark forever, so
its folder joined every scan. A library scan now takes the mark off once it
found every file of the book unchanged. "Force rescan" now also works for these
books: it reads all their files again even when none of them changed.
