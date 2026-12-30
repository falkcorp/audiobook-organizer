### Added

#### Point a book at the library's own copy of its iTunes file

The "repoint book file rows" job can now move a book's file record out of the iTunes folder
when the library already has a file with the same audio. Set `same_audio_copy` on the item:
both files are read in full to prove it, also when only their tags differ. The book keeps its
details, length and listening progress, the iTunes file stays where it is, and the change can
be previewed and undone.
