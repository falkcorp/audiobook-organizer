### Fixed

#### Releases no longer fail when a CI change lands meanwhile

GitHub refuses a version tag on a commit once main's CI files have moved on. Such a
release run now ends without a release, and the newer commit's run makes it.
