### Fixed

- The Dupes queue compares whole books, not file fragments. The title-only
  exact rules no longer pair a book under 30 minutes (a chapter or track), two
  titles with different track or volume numbers, or a title that is just the
  author's name. Same-runtime matching no longer pairs titles that differ by a
  replaced word ("Darkwar" vs "Demonwar"). Title, ISBN/ASIN and metadata-record
  matches are dropped when the runtimes are more than 20% apart, unless one is
  an exact multiple of the other (a book counting the same audio twice), which
  stays in the queue with the gap named.
- No new pairs are made with a book that is in the trash or already merged
  into another, and a merge or "Keep A/B" closes pending pairs that still name
  the linked-away book. `dedup.drain-stale` clears existing pairs of all these
  kinds (new reasons `retired_book`, `fragment`, `duration_title_loose`,
  `runtime_gap`).
- Dupes cards (phone and desktop) say which rule matched ("Same author and
  title", "Identical file content", ...) instead of "exact", the phone card no
  longer shows a meaningless 100% for exact pairs, and it warns when the two
  runtimes differ.
