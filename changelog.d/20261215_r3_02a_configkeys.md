### Changed

#### R3 prep: the config rename table moves out of the cutover package

- The rename table, HEAD's config key data, the OAuth fold and the retired
  env-name list moved from `internal/books/cutover` to a new package,
  `internal/books/configkeys`. The live config view (`internal/books/appconfig`)
  uses them every day, while the rest of the cutover package only ran once,
  during the R2 upgrade. Moving them first lets R3-02 delete the cutover code
  without touching the config view. No behaviour change: the rename-table
  golden, the core projection and `deploy/retired-env-names.txt` differ only in
  the package path they name.
- The OAuth fold no longer runs M2's whole config planner to build provider
  entries: `configkeys.OIDCFold` builds them, and M2's planner calls it.
