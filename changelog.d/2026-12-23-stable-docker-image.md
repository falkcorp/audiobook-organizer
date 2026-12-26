### Added

- Each stable promotion publishes the Docker image again, as `ghcr.io/falkcorp/audiobook-organizer:<version>` and `:stable`, for linux/amd64 and linux/arm64. The image holds the promoted release's own binaries, checked against the sha256 recorded in the stable channel manifest, not a rebuild.
