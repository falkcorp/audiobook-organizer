// file: internal/books/configkeys/head_removed_keys.go
// guid: 95ea50e0-6907-4194-ba49-1273ad632242

// FROZEN COPY of HEAD (748fd787a) removed-setting key table; read-only; deleted in R3 with the other HEAD-format readers (05-config §1.12.2, 03 §3.8).

package configkeys

// headSqliteRemovedMessage explains the removal of the SQLite opt-in in terms an
// operator can act on: which knob is gone, why it is gone, and what to do.
const headSqliteRemovedMessage = "the enable_sqlite setting (the --enable-sqlite3-i-know-the-risks flag) " +
	"was removed: SQLite is no longer selectable as the database backend and PebbleDB is the only backend"

// headAutoFetchRemovedMessage explains the removal of auto_fetch_metadata.
const headAutoFetchRemovedMessage = "the auto_fetch_metadata setting was removed: nothing ever read it. " +
	"Each auto-fetch has its own switch: organize's fetch_metadata_first, the iTunes import's fetch-metadata option, " +
	"and the per-book Fetch button"

// headWriteBackupBeforeRemovedMessage explains the removal of the second backup switch.
const headWriteBackupBeforeRemovedMessage = "the metadata_scoring.write_backup_before setting (formerly " +
	"write_backup_before_tag_write) was removed: create_backups is the one switch for keeping a .bak-* " +
	"copy of a file before a tag write"

// headDownloadClientRemovedMessage explains the removal of the qBittorrent and
// SABnzbd client settings. Only the Deluge settings under download_client.torrent
// are still read.
const headDownloadClientRemovedMessage = "the qBittorrent and SABnzbd download-client settings were removed: " +
	"nothing ever read them. Only the Deluge settings under download_client.torrent are still used; " +
	"delete this block, including any stored qBittorrent password or SABnzbd API key"

// headUnreadSettingsRemovedMessage explains the removal of the eleven settings that
// were loaded, saved and shown on the Settings page but never read by any code.
const headUnreadSettingsRemovedMessage = "this setting was removed: it was stored and shown on the Settings page " +
	"but nothing ever read it, so changing it had no effect"

// headReviewServerQueryRemovedMessage explains the removal of the flag that chose
// between the Review > Metadata lane's two ways of loading its queue.
const headReviewServerQueryRemovedMessage = "the review_metadata_server_query setting was removed: the Review > " +
	"Metadata lane always asks the server for one filtered page (view=page) and the full-index mode it " +
	"switched away from is gone, so there is nothing left to switch"

// headActivityDBRemovedMessage explains the removal of the SQLite activity
// database's location settings.
const headActivityDBRemovedMessage = "this setting was removed with the SQLite activity backend: Pebble, inside the " +
	"main database, is the only activity store, so there is no separate activity database to place or move. " +
	"An existing activity.sqlite file is left where it is and can be deleted by hand"

// headGuestServiceTokenRemovedMessage explains the removal of the shared guest
// Cloudflare Access service token that invitations used to hand out.
const headGuestServiceTokenRemovedMessage = "the shared guest Cloudflare service token (INVITE_CF_ACCESS_CLIENT_ID and " +
	"INVITE_CF_ACCESS_CLIENT_SECRET) was removed: guests now get through Cloudflare by email login, because " +
	"accepting an invitation adds the invitee's email to the guest Access policy (CF_ACCOUNT_ID, " +
	"CF_GUESTS_POLICY_ID, CF_POLICY_API_TOKEN). Delete both variables, and revoke the service token in Cloudflare"

// headGoogleBooksDailyLimitRemovedMessage explains the removal of the two Google
// Books daily-limit settings, which the F7-09 integrations flip moved onto the
// google-books integration instance (M6 carried any set value across).
const headGoogleBooksDailyLimitRemovedMessage = "this Google Books daily-limit setting was removed: the daily total " +
	"and the background cap are the google-books integration instance's daily limit now (Limits.Daily: total and " +
	"background), set with PUT /api/core/v1/integrations/metadata/instances/google-books; the upgrade that moved " +
	"them there carried any value this setting held"

// headRemovedKey is a setting that used to exist and no longer does (HEAD:
// removedConfigKey). HEAD's fileOnly flag, which only decided whether the
// viper startup scan warned about an environment name, is not carried: the
// cutover read never warns.
type headRemovedKey struct {
	key     string
	message string
}

// headRemovedKeys lists retired settings. A slice rather than a map so the
// first match — and therefore the error text — is deterministic.
//
// Two paths consume it, with opposite policies on purpose:
//   - PUT /api/v1/config REJECTS (400) a payload carrying any of them, with the
//     key's own removal message. Dropping one silently would tell a client its
//     change applied. This includes viper/flag-only names that were never API
//     fields: since 2026-09-12 every key Config does not have is refused (see
//     unknownConfigKeys), and a removed key gets the more useful message.
//   - Startup (viper config file / environment, the config.yaml next to the
//     database, and legacy per-key settings rows) only WARNS. A stale key in a
//     file the operator wrote years ago must never stop the server starting.
var headRemovedKeys = []headRemovedKey{
	{key: "enable_sqlite", message: headSqliteRemovedMessage},
	// The viper/env name of the removed --enable-sqlite3-i-know-the-risks flag
	// (env: ENABLE_SQLITE3_I_KNOW_THE_RISKS under viper.AutomaticEnv).
	{key: "enable_sqlite3_i_know_the_risks", message: headSqliteRemovedMessage},
	// Removed 2026-09-12. Listed so a config file, the environment or a legacy
	// settings row still carrying it gets the removed-setting warning instead of
	// being ignored in silence. The web settings page no longer sends it.
	{key: "auto_fetch_metadata", message: headAutoFetchRemovedMessage},
	// Removed 2026-10-10 (01-P79b). The flat legacy row/blob name and the
	// nested viper/env name.
	{key: "write_backup_before_tag_write", message: headWriteBackupBeforeRemovedMessage},
	{key: "metadata_scoring.write_backup_before", message: headWriteBackupBeforeRemovedMessage},
	// Removed 2026-10-17 (01-P76). Whole blocks, so the nested credentials
	// (qBittorrent password, SABnzbd API key) are scrubbed from config.yaml on save.
	{key: "download_client.torrent.qbittorrent", message: headDownloadClientRemovedMessage},
	{key: "download_client.usenet", message: headDownloadClientRemovedMessage},
	// Removed 2026-10-17 (01-P80): loaded and saved but never read. api_keys was
	// an empty struct. language is the TOP-LEVEL key only; catalog.language is a
	// different, live setting and is not matched by a literal top-level lookup.
	{key: "metadata_review_default_view", message: headUnreadSettingsRemovedMessage},
	{key: "default_user_quota_gb", message: headUnreadSettingsRemovedMessage},
	{key: "memory_limit_type", message: headUnreadSettingsRemovedMessage},
	{key: "cache_size", message: headUnreadSettingsRemovedMessage},
	{key: "memory_limit_percent", message: headUnreadSettingsRemovedMessage},
	{key: "memory_limit_mb", message: headUnreadSettingsRemovedMessage},
	{key: "log_format", message: headUnreadSettingsRemovedMessage},
	{key: "enable_json_logging", message: headUnreadSettingsRemovedMessage},
	{key: "auth_rate_limit_per_minute", message: headUnreadSettingsRemovedMessage + "; sign-in attempts are limited by fixed per-IP and per-account throttles, not a setting"},
	{key: "api_keys", message: headUnreadSettingsRemovedMessage},
	{key: "language", message: headUnreadSettingsRemovedMessage},
	// Removed 2026-10-19 (02-PR19). It was ON in production from 2026-10-18.
	{key: "review_metadata_server_query", message: headReviewServerQueryRemovedMessage},
	// Removed 2026-10-19 (01-P75) with the SQLite activity backend. The
	// environment names (ACTIVITY_DB_PATH, ACTIVITY_DB_MOVE_ON_CHANGE) are no
	// longer explicitly bound, but cmd's initConfig calls viper.AutomaticEnv(),
	// so a stale ACTIVITY_DB_PATH in the environment still reaches viper and
	// warnRemovedViperKeys warns about it. A config file, a legacy per-key
	// settings row and an update payload can carry them too; a stored blob
	// drops them silently. activity_backend itself is still a setting: it is
	// validated, and "sqlite" stops startup (config.ValidateActivityBackend).
	{key: "activity_db_path", message: headActivityDBRemovedMessage},
	{key: "activity_db_move_on_change", message: headActivityDBRemovedMessage},
	// Removed 2026-10-21 (public-surface hardening). The pair was environment
	// only; both names warn at startup and a PUT naming one is refused with the
	// removal message.
	{key: "invite_cf_access_client_id", message: headGuestServiceTokenRemovedMessage},
	{key: "invite_cf_access_client_secret", message: headGuestServiceTokenRemovedMessage},
	// Retired 2026-12-19 (F7-09-GB-ROWS), one release after the F7-09 flip
	// whose M6 step read them. Not a HEAD removal: this frozen table is the
	// rename table's source, so a key leaves HEAD's Config here too.
	{key: "google_books_daily_limit", message: headGoogleBooksDailyLimitRemovedMessage},
	{key: "google_books_background_daily_limit", message: headGoogleBooksDailyLimitRemovedMessage},
}
