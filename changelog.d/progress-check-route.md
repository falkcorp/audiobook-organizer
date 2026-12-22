### Added

#### Ask whether anyone has listened to a book before trashing it

`POST /api/v1/audiobooks/progress-check` takes up to 500 book ids and says, for
each, whether any user has a position, a finished mark, other listening state or
a bookmark on it. It works on live books, where the trash listing only covered
books already in the trash, and never says whose state it is.
