### Fixed

- The Settings "Update" button now installs a release. The apply asked for an
  asset named `audiobook-organizer-<os>-<arch>`, which no release has ever
  published, so it answered "no asset" every time; it now asks for the
  goreleaser name releases carry (`audiobook-organizer_Linux_x86_64` and
  siblings), as `updater fetch-release` already did. The download is no longer
  cut off by a 30-second whole-request timeout (a release binary is ~150 MB);
  core's idle and total download limits bound it instead. The downloaded
  binary must now pass the `--version-json` self-test before it is swapped in.
  Unattended apply is still check-only (#5306).
