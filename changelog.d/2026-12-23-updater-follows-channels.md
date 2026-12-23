### Changed

#### The updater follows the bleeding-edge, nightly and stable channels

The update channel setting now offers `bleeding-edge`, `nightly` and `stable`
(still `stable` by default). A saved `prerelease` or `develop` keeps working
and is read as `bleeding-edge`. Update checks now read the channel lists the
release job publishes, and every downloaded update must match the SHA-256
listed there before it is tested or installed; a download that does not match
is deleted and the update stops. Where the channel lists come from,
`core.updater.channel_manifest_url`, can be set only in the config file, the
environment or a flag, never from Settings. Setting it to an empty value in
the config file goes back to the GitHub releases feed (an empty environment
variable counts as unset and does not).
