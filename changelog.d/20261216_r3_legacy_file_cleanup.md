### Removed

- HEAD's settings encryption key is retired (R3-03). Books' boot no longer runs the key guard or loads `.encryption_key`, the two startup rows `guardAgainstKeyRegeneration` and `initEncryption` are gone from core's startup table, the pre-migration checkpoint no longer copies the key, and a settings row can no longer be stored as a secret (`SetSetting(..., isSecret=true)` returns `ErrSecretSettingsRetired`; secrets live in core's keyring). Nothing had decrypted a settings row since F3-07.

### Added

- Books' start hook `books.legacy-file-cleanup` (R3-03) deletes HEAD's leftovers at every boot: `library.bleve` and `library.bleve.rebuilding` (beside the store and in the state directory) always, and `.encryption_key` (state directory and the store's directory) only once core's keyring is exported. While `secrets_keyring_not_exported` is raised the key is kept and the hook logs why. When it deletes the key it logs that the off-host copy taken before R2 is now the only one. Each deletion runs through the labelled state filesystem (`books.legacy-file-cleanup.encryption_key`, `books.legacy-file-cleanup.library_bleve`) and is covered by a crash-matrix scenario; a failed deletion is logged and retried at the next boot, never a failed boot.
