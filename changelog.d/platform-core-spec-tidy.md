### Fixed

#### The old-settings-file message no longer names a setting that does nothing

The message shown when a leftover `~/.audiobook-organizer.yaml` stops the start
told you to use `--config` or `ABO_CONFIG`. Nothing reads `ABO_CONFIG`, so it now
names `--config` only.
