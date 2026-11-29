- [ ] **F4-08-SHIPPED-L2** Add books level 2 (M3) to `ShippedLevels` when F4-08 ships.
      `internal/books/cutover/stepids.go`'s `ShippedLevels` pins books level 1
      = {M2} only. The release that turns the identity flip on must append
      `BooksIdentityLevel: {IdentityCutoverID}` (books level 2 = {M3}) in the
      same change, so `ValidateCutoverList` refuses a later data step that
      would join level 2 instead of raising level 3. Never edit the level-1
      row.
