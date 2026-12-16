<!-- file: docs/executive-summaries/2026-12-16-abs-genres-authors-executive-summary.md -->
<!-- guid: 54b61f75-27d3-4bbb-a073-fd55ae6d011f -->

# Genres and separate authors in Audiobookshelf (2026-12-16)

## What was wrong

- **No genres.** Books matched on Audible showed no genre in Audiobookshelf.
  We fetched Audible's categories but only kept them as internal tags, never as
  the book's genre. Only 14 of about 34,000 books had a genre at all.
- **Combined authors.** 691 books showed one "author" that was really two or
  three people, like "J.N. Chaney, Terry Maggert", or an author plus a
  translator, like "Alexey Osadchuk, Andrew Schmitt - translator". Audible gives
  us a proper list of people, but we glued it into one line and then tried to
  cut it apart again. The cutting was cautious and often gave up, so the whole
  line became one author. New ones were still appearing.

## What changed

- Audible's top-level categories (for example "Science Fiction & Fantasy") are
  now saved as the book's genres, and Audiobookshelf lists them. A new task,
  "Update book genres from Audible", fills them in for every book that has an
  Audible ID. Each change can be undone per book.
- Author lists from Audible and the other metadata sources are now kept as
  lists. Each author gets their own entry, and translators are no longer listed
  as authors.
- The existing "Split combined author credits" repair can now also fix the
  author-plus-translator records. They show up as review rows to approve.

## What is left

- Run the genre task on the live server (preview first), then run the combined
  author repair and approve its review rows.
