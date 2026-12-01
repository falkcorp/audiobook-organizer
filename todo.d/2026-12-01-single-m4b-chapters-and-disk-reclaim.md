- [ ] **TODO-SINGLE-M4B-CHAPTERS-RECLAIM** Real chapters from the provider, one clean
      single m4b per book, and an opt-in cleanup that reclaims the disk the old copies
      use. Owner rulings 2026-12-01: multi-file books are NOT chaptered in place; build
      ONE new single m4b carrying the chapters and metadata, move the old version to a
      soft-deleted state; cleanup is USER-CONFIGURABLE (on/off, retention days, default
      off); before anything is removed an audio fingerprint must show the new and old
      files are the same recording; then remove the torrent from Deluge and the old
      copies. Nothing here is built. Finding behind it: no code fetches provider
      chapters (`internal/metadata/audible.go` reads catalog fields only); stored
      chapters come only from markers probed in the audio files
      (`scanner.PersistChaptersForBook`, `maintenance.chapters-backfill`).
      Review 2026-12-01 (plan 1.3.0): seven owner questions remain (retention days,
      bitrate, refused chapters, ledger vs rows, `superseded` status, torrents holding
      unimported audio, re-download block); decodes must run on the decode worker.
      Full plan, phases, tests, rollback and open questions:
      `docs/plans/2026-12-01-single-m4b-chapters-and-disk-reclaim.md`. Sequence it after
      the platform-core deploy and the ASIN backfills, because it needs applied ASINs.
