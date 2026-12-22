### Fixed

#### Searching for a title with a colon finds the book

Typing `Dune: Messiah` in the library search returned nothing. The search
grammar read any word before a colon as a field name, so this asked the index
for a field called "Dune", which it refused. A colon now makes a field term only
after a real field name (`title:`, `author:`, `tag:` and so on). After any other
word it is punctuation.

Other punctuation that hid books is fixed with it:

- A curly apostrophe (what phones type) and a straight one now match each other,
  in the library search and in the Title filter on the Apply and Review pages.
- A trailing `*` works after a hyphen, an apostrophe or other punctuation
  (`catch-22*`).
- Audiobookshelf search ignores punctuation when the text as typed does not
  match, so `dune messiah` finds "Dune: Messiah" and `cant hurt me` finds
  "Can't Hurt Me". This covers titles, authors, narrators and series.
