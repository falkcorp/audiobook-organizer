### Fixed

#### One flagged book no longer pulls a whole library folder into a scan

A scan walks the folder of every book flagged for a rescan. For a book stored
as a folder it walked the folder above it, which could be the author's folder
or the whole library root. It now walks the book's own folder. When a flagged
book is a single file lying directly in a library root, only the files directly
in that root are looked at.
