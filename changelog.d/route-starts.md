### Added

- Core task kinds can declare route arms (`Perms.RouteStarts`): a module's own
  route starts the kind on that route's gate instead of Start, records
  `route:<name>`, and skips the app's start floor. The ten HEAD routes that
  start books jobs (iTunes import, batch candidate fetch, Open Library
  download/import, author and series duplicate refresh, series prune and
  deduplicate, bulk write-back, diagnostics AI submit) are declared as arms, so
  they keep HEAD's permission instead of failing with a 500 under the floor.
