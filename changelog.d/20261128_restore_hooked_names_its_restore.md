### Fixed

- The record that says a restore's hooks completed now names the restore that wrote it. A restore boot records it under its restore intent's key and a replaced store records each external restore line under that line's own identity in the verified journal; a record that carries another key, or none, is left where it is and ignored, and the hooks run. A warning names each affected restore line.
- A restore's intent ID now ends in 128 random bits; IDs staged by earlier builds are still accepted. An identity boot whose restore has no usable intent ID is refused with a named error instead of running its hooks without a name for the run.

### Changed

- Upgrade note. Who is affected: an installation whose store was replaced outside the restore flow (data put in place by hand, a damaged location record, or a restore that was refused at start-up and left in place) while running the build between the identity flip and this fix. Installations whose store was not replaced that way are not affected.
- What you will see: on the first start after the upgrade, and again after restoring a backup taken after such a replacement, API keys are refused, every user is signed out, and pending invite links, password-reset and other temporary sign-in links, and unused bootstrap tokens stop working. The log carries one warning that gives the number of keys.
- What to do: sign in and re-enable each API key, and send new links where needed. After upgrading, take a fresh backup and prefer it; restoring a backup taken before the upgrade repeats this.
