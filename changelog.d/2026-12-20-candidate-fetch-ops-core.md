### Fixed

#### Resume Review and Only Unmatched recognize candidate fetches stored in core

After the task migration, the review picker could appear empty and Only Unmatched
could search books that already had matches. The picker, results page and
latest match lookup now use core run IDs alongside older operations, counting
each run once. Runs whose results exist only in migration checkpoints still
have no readable results.
