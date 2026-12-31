### Added

- API keys have a type with its own prefix: `mck_` a person's own key, `mcp_` a key for an AI app, `mca_` the automatic admin key a bootstrap token buys, `mcr_` the start-up read-only key. Existing keys keep working. `core.auth.apikey.block.<type>` (switches under Settings, API Keys, All Keys) refuses every key of a type at once, without changing the keys.

### Changed

- The API key list leaves out automatic keys unless All Keys is on, and then shows only the ones that still work. Revoked and expired automatic keys stay in the audit log.

### Fixed

- An expired API key is shown as expired instead of active, and its record is closed within minutes of running out (`core.apikey.expire` in the audit log), the older ones included.
