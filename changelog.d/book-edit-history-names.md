### Added

#### Edit history says who made each change

Every row a book edit, a metadata apply or an undo records now names the account
that did it, and "through an AI app" with the key's name when it came through the
AI endpoint. The edit-history dialog shows it. Only accounts that may edit books
see the names; older rows have none.

### Fixed

#### The edit-history dialog was always empty

The dialog read the wrong field of the server's answer, so it listed no changes
for any book. It now lists them.

#### A hand edit can be undone

Editing a field by hand locks it against later metadata fetches, and that lock
also refused the person's own undo of the edit. Undo now puts the previous value
back and moves the lock to it (an emptied field is unlocked). Hand edits also
record the full author and narrator lists, so undoing an author change brings
co-authors back. Edits saved before this change recorded no previous value for
locked fields; undoing one of those is still refused, not guessed.
