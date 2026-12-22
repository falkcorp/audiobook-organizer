- [ ] **Edits that still do not reach the file tags** (left from #5592)
  - Renaming or merging an author, narrator or series does not mark its books,
    so their files keep the old name. Marking them rewrites many files at once:
    needs the owner's OK first.
  - Clearing a field leaves the old value in the file: `BuildFullTagMap` omits
    empty values.
  - An undo that only puts author credits back does not mark the book.
