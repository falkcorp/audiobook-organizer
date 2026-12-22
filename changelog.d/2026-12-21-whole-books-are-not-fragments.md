### Fixed

#### The fragment repair no longer folds whole books into another book

"Fragment consolidation" folds stray chapter files into the book they belong
to. It took any file that matched one listed by a multi-file book, without
asking how long it was. An author's whole folder imported as one book therefore
swallowed that author's novels: "Logan Jacobs" (1,050 h) absorbed Blood Mage 2,
Monster Girl Islands 2 to 7 and others, and runs on October 8, October 23 and
December 16 folded several hundred long books this way.

- A file of 2 hours or more (the existing chapter limit) is now held for review
  and never folded into another book. So is a file of unknown length whose size
  could reach that.
- Nothing is folded into a book that is titled with its author's name.

Books that were already folded away stay in the trash until they are restored.
