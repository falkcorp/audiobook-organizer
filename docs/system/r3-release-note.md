<!-- file: docs/system/r3-release-note.md -->
<!-- guid: c70e0c56-13fc-406a-9683-b648b2620b7e -->

# Release notes: R3 (cleanup and the upgrade floor)

## Before you upgrade

This release needs a database that ran v0.233.0. An older database stops the service at start with the message `install v0.233.0 first`: install that release, start it once, then upgrade.

The first start of this release deletes the old settings key file `.encryption_key` and the old search index directory. Keep your off-host copy of `.encryption_key` with any backup taken before v0.233.0: restoring such a backup needs it, and needs v0.233.0 installed first.

On an install whose secrets keyring has not been exported yet (the `secrets_keyring_not_exported` health warning is raised), the key file is kept and its deletion is retried at each start until the keyring is exported. The search index directory is deleted either way.

## If the service will not start

An older database makes the service exit with code 78. Its last log line is `install v0.233.0 first`; under Docker, that line in `docker logs` is the message.

- **systemd:** the unit does not restart the service (`RestartPreventExitStatus=78`).
- **macOS (launchd):** launchd would restart the service at once, so the binary waits 60 seconds before it exits 78. Stop the job with `launchctl bootout gui/$(id -u)/<your job label>` before you install the R2 release.
- **Docker:** `restart: unless-stopped` restarts the container. Stop it with `docker compose stop` before you install the R2 release.

Then install the R2 release (v0.233.0), start it once so that it migrates the database, and upgrade again.

## Restoring an old backup

An archive taken before v0.233.0 cannot be restored by this release. To restore one:

1. Install v0.233.0.
2. Put the archive's off-host `.encryption_key` and the gap-fill `config.yaml` into the state directory and beside the database.
3. Restore the archive with `storage restore-offline --archive`.
4. Start the service once, so that it migrates the database.
5. Upgrade to this release.

Without the off-host `.encryption_key`, v0.233.0 refuses to migrate the restored store, because this release deleted the host's copy.

## Removed options

- The `--db-type` and `--enable-sqlite3-i-know-the-risks` command-line flags are removed (they had no effect since PebbleDB became the only backend). A service definition or script that still passes either flag fails to start with `unknown flag`: remove the flag.
- A setting can no longer be stored as an encrypted secret row: secrets live in the secrets keyring.

## Page addresses

The new interface shell (new page addresses) is not part of this release; it ships in R4. Page addresses do not change in R3.
