### Fixed

- **Scan: books of short chapters stop being queued on every scan.** The
  too-small-file guard judged a multi-file book by its first chapter alone, so
  a book whose chapters are each under the minimum size was saved and stamped
  as that one file and its other chapters were never stamped. A multi-file book
  is now judged by the size of all its chapters, and a genuinely small one
  still gets every chapter stamped.
- **Scan: trashed books no longer pull their folders into every scan.** The
  dirty-folder list now leaves out books in the trash; a restored book keeps its
  rescan flag and its folder joins the list again.
