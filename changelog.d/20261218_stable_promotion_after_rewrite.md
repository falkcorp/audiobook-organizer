### Fixed

- The scheduled stable-channel promotion no longer crashes when a nightly in the channel history was recorded before the 2026-12-16 history rewrite: it now resolves each nightly through its tag, falls back to the recorded commit, and skips an entry neither resolves.
