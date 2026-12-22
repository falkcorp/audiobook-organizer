### Fixed

#### A rename no longer points a book at a folder it shares

A metadata apply or a tag write-back that renamed a one-file book set the
book's path to the file's folder, so the book claimed every other book in there
(#5682). A one-file book now keeps its file as its path. A book with several
files gets the folder only when no other book has a file in it or uses it as
its path; otherwise its path is its first file. Library copies made by organize
follow the same rule. Books already changed this way are not repaired by this
change.
