### Fixed

- The nightly race run no longer fails on Macs for reasons other than the code: the Ogg tests use an encoder Homebrew's ffmpeg has, the transcode test finds ffprobe wherever it is installed, and a timing estimate made for GitHub's runners only warns there.
