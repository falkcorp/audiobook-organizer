### Fixed

- A library scan no longer brings a trashed book back. When the library copy of a book was in the trash, the organize step after a scan took its hidden original for a book without a library copy and made a new, visible one. That step now only brings in visible books that were never organized, and it adds no file record to any other book. A full library organize leaves such a book alone too and counts it as `copy_in_trash`; restore the book from the trash to get it back.
