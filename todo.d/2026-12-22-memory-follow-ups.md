- [ ] **DELUGE-FUZZY-LOOKUP-DEAD** `GetBookFileByAcoustIDFuzzy` has answered "no
      match" on every warmed store since the fingerprint segments left the
      in-memory rows, so Deluge discovery's near-match check never fires. Move
      `IsContentFingerprintTracked` to the fingerprint index, then delete the
      method.
