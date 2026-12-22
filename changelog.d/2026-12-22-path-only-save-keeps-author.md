### Fixed

- Saving a book's path, title or any other field no longer changes the author
  or series the book shows. When a book's author link pointed at a different
  name than the one stored on the book, a save that never mentioned the author
  replaced the shown name with the linked one, so a book could start showing
  its own title as its author. Only a save that sends an author or a series
  now updates them (#5708).
