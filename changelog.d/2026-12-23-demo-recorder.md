### Fixed

#### Demo recorder runs again and cleans up after itself

`scripts/run_demo_recording.sh` now starts its own loopback server on an empty, temporary store with its own library roots, signs in with the one-time bootstrap token, and removes the whole workspace on exit. It no longer touches the checkout's `audiobooks.pebble`, installs packages at the repository root, or polls `https://` on a server with no certificate. It raises that server's rate limit to 1000 requests a minute, because the recorder's page reloads passed the default 100.

`scripts/record_demo.js` imports from a directory the server is allowed to read, starts the metadata fetch and organize as core tasks and waits for them (the old operation routes are gone), reads the current response shapes, and removes its fixture directory whether the run passes or fails.
