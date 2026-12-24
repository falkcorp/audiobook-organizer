### Fixed

- Search Metadata finds a book whose store title differs from yours. Audible files some series
  under one title for every volume, so searching a volume by its own name found nothing. A search
  that finds nothing is now asked again by the series, and the volume with the book's number and
  length comes first. The window says when it did this.
- A series typed with an empty title box is searched as typed. The book's own title was put back
  in without saying so, and the series was never sent to any source.
- An empty result names the author it was held to and offers the results by any author.
- The multi-book search window shows a failed search as an error, not as "No results found".
