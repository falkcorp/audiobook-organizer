### Fixed

#### The upgrade-floor refusal no longer says "below" for a store past the floor

- A store whose version is already past its upgrade floor but which never ran
  a data migration the floor requires was refused with "at version 71, below
  its upgrade floor 66". It now reads "at version 71 but has not applied what
  its upgrade floor 66 requires (missing: ...)"; the "below" wording is kept
  for a store that really is below the floor (`core/storage/spec.go`).
