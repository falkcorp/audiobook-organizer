### Fixed

#### Dedup triage — title_leak no longer purgeable; new `stale` class for retired books

A 208-pair stratified sample of the 2,304 pending `title_leak` candidates on
production (2026-12-09) found 1,720 of them point at a book that is already in
the trash or merged into another book, and that among pairs of two live books
about 44% were real duplicates. `maintenance.dedup-exact-triage` now puts any
pair with a retired side in a new purgeable `stale` class (dismissed on apply,
reopenable), keeps `title_leak` in the review queue instead of dismissing it,
and calls a pair genuine when the two books share an audio file (same content
hash, or matching-length files covering at least half of the shorter book).
The book and file reads behind the pass now run on a bounded worker pool.
`PurgeStaleCandidates` (run by every full scan) also deletes pending pairs with
a retired side, which no emitter would ever produce again.
