### Fixed

- The record that says a restore's hooks completed now names the restore that wrote it. A restore boot records it under its restore intent's key and a replaced store records each external restore line under that line's own identity in the verified journal; a record that carries another key, or none, is left where it is and ignored, and the hooks run. A warning names each affected restore line.
- A restore's intent ID now ends in 128 random bits (it had 32); IDs staged by earlier builds are still accepted. An identity boot whose restore has no usable intent ID is refused with a named error instead of running its hooks without a name for the run.

### Upgrade note

- Who is affected: an installation that restored a backup while running the build between the identity flip and this fix. Installations that did not are not affected.
- What you will see: on the first start after the upgrade, and again after restoring a backup made before it, API keys are refused and admins are signed out. The log carries one warning that gives the number of keys.
- What to do: sign in and re-enable each API key. After upgrading, take a fresh backup and prefer it; restoring a backup made before the upgrade repeats the key confirmation.
