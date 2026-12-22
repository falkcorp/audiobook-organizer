### Fixed

#### Combined author names the splitter refuses are settled by the book's applied metadata

The combined-author fixer held a book whenever its author name could not be split safely, or was
really a book title. When Audible metadata was applied to that book, its author list now replaces the
bad record (new class `split_from_applied_metadata`, always a review row). Listed authors are matched by
Audible author id first, then by name; two people with one name are still held. Every held row now
says which evidence was missing.
