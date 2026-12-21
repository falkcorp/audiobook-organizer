### Changed

- 18 more maintenance jobs now lock only the books they are working on instead
  of the whole library, among them the author repairs, the tag, duration and
  intro backfills, write-back, same-path duplicate merge and the trash purges.
  Each re-reads its books after taking the lock and skips one that was deleted
  or changed meanwhile. 71 of the 77 maintenance jobs are now per book; the six
  left (index rebuilds, the retention sweep and the empty author and narrator
  purges) work on the whole library, not on books.
