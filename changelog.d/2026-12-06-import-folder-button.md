### Added

#### Library: "Import folder" button imports a folder as one book

The Library toolbar has a new **Import folder** button. It opens a dialog where
you pick a folder on the server (or type its path) and imports every audio file
directly in it as ONE book, in chapter order, through `POST /api/v1/import/folder`
(added in #5238, which had no UI until now). This is the way in for a multi-file
download whose chapters each carry their own title tag, which a scan splits into
several books. Files are not moved unless "Organize into library after import" is
ticked. A refusal (already in the library, still downloading, audio in
sub-folders, outside the allowed folders) is shown in the dialog with the
server's reason, so another folder can be picked without starting over.
