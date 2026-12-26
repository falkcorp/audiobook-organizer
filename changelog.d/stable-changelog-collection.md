### Fixed

#### Stable releases update the changelog again

When a build moves to stable, the release workflow collects its pending notes
under the promoted version. Notes added or edited on `main` while the build
waited for promotion stay available for the next release.
