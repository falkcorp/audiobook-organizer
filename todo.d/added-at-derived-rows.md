- [ ] **TODO-ADDED-AT-DERIVED-ROWS** Carry the date added through the other code paths
      that mint a new book row from an existing one, as copy-organize now does
      (`database.InheritedAddedAt(src)` on the new row plus one test each): the M4B
      transcode version (`internal/server/transcode_version.go`) and the split-version,
      split-file and split-to-one handlers (`internal/server/handlers/versions.go`). Until
      then a transcoded or split book still shows up as newly added in AudioBooth's
      Recently Added. Found while fixing copy-organize on 2026-12-02.
