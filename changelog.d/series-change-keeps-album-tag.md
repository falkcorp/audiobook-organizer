### Fixed

#### Changing a book's series no longer erases the album tag in its files

Write-back sends only the tags that differ from the file. When the series had
changed and the album was already right, the tag writer took the missing album
to mean "clear it" and blanked it. The album now stays as it is. A file that
lost its album this way gets it back the next time the book's tags are written.
