### Changed

#### The updater follows the bleeding-edge, nightly and stable channels

The update channel setting now offers `bleeding-edge`, `nightly` and `stable`
(still `stable` by default). A saved `prerelease` or `develop` keeps working
and is read as `bleeding-edge`. Update checks now read the channel lists the
release job publishes, and every downloaded update must match the SHA-256
listed there before it is tested or installed; a download that does not match
is deleted and the update stops. An operator can go back to the GitHub
releases feed by setting `core.updater.channel_manifest_url` to an empty value.
