### Added

#### One review queue for everything that needs you

The Review page now opens on "All", and the phone app's Review tab shows the same queue: metadata matches, applies that failed, folder groups, author and series names, and finished repair trials, one section each. Only things that need a decision are listed, and every card starts by saying why it is waiting. The number on Review counts the whole queue.

Metadata has "Apply all ready", which finds the matches where the length and either the ASIN or the title and author agree, lists them for confirmation, and fills in empty fields only. A match that changed while it was on screen comes back for another look instead of failing.

A Duplicates section exists but is off (`modules.books.review_queue.dupes_enabled`) until pairs have been spot-checked. New route: `GET /api/v1/review/summary`. The metadata review list accepts `preset=actionable` and `chip=apply_stuck`.
