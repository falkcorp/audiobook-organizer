- [ ] **BOOKS-BACKUP-ARTIFACTS** (post-launch, after R3) Let books declare
      backup artifacts beyond core's database backup, chosen by a user
      setting: e.g. cover images, sidecar/metadata files, transcripts,
      chapter data. Owner decision 2026-12-09: F8-04a ships with books
      declaring NO artifacts (core backs up the store); this is the follow-up.
      Done = a Settings > Backup option listing what to include (default:
      DB only), books registers the chosen sets as core backup artifacts,
      restore puts them back, and retention/size are shown before enabling.
