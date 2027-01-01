// file: internal/books/store/keyfamilies.go
// guid: 12fbfb04-5d87-4708-8975-48081212acb1

package store

import (
	"bytes"
	"sort"
	"strings"
)

// KeyFamily is one key prefix family in the main Pebble store.
//
// Owner is the file that writes the family. Description says what the keys
// hold. The registry below is the single source for the db-census endpoint and,
// later, for the generated key-schema document — add a family here when you add
// a new key prefix, or its keys will show up in the census as "(unregistered)".
type KeyFamily struct {
	Prefix      string `json:"prefix"`
	Description string `json:"description"`
	Owner       string `json:"owner"`
}

// unregisteredFamily names every key range that no registered family covers.
const unregisteredFamily = "(unregistered)"

// keyFamilies is the registry. Nesting rule: a family whose prefix starts with
// another family's prefix is that family's child, and the parent's census
// figures exclude every registered child (see keyFamilyRanges).
//
// Several families are built from a runtime argument rather than a literal and
// so are invisible to a grep for their full prefix: the act:<tier>: primaries
// (pactPrimaryKey over actTiers) and book:asin:/book:isbn10:/book:isbn13:
// (isbnIndexKey). They are real on-disk families and are registered anyway.
var keyFamilies = []KeyFamily{
	// ── Core (reserved) ──
	// Core's keyspaces (c/<subsystem>/) and module keyspaces (m/<module>/),
	// registered from R1's first core PR so the census reports them by name
	// (05-storage §5S.3.4). Nothing writes them yet; no books family may nest
	// under them.
	{"c/", "reserved: core keyspaces", "core"},
	{"m/", "reserved: module keyspaces", "core"},

	// ── Activity log (PebbleActivityStore shares the main DB) ──
	{"act:", "activity log: tier primaries plus op/book/filter indexes", "internal/books/store/pebble_activity_store.go"},
	{"act:audit:", "activity primary rows, audit tier", "internal/books/store/pebble_activity_store.go"},
	{"act:batch:", "activity primary rows, batch tier", "internal/books/store/pebble_activity_store.go"},
	{"act:bk:", "activity index by book id", "internal/books/store/pebble_activity_store.go"},
	{"act:change:", "activity primary rows, change tier", "internal/books/store/pebble_activity_store.go"},
	{"act:debug:", "activity primary rows, debug tier", "internal/books/store/pebble_activity_store.go"},
	{"act:digest:", "activity primary rows, daily digest rollups", "internal/books/store/pebble_activity_store.go"},
	{"act:info:", "activity primary rows, info tier", "internal/books/store/pebble_activity_store.go"},
	{"act:lvl:", "activity filter index by level", "internal/books/store/pebble_activity_filter_index.go"},
	{"act:op:", "activity index by operation id", "internal/books/store/pebble_activity_store.go"},
	{"act:src:", "activity filter index by source", "internal/books/store/pebble_activity_filter_index.go"},
	{"act:system:", "activity primary rows, system tier", "internal/books/store/pebble_activity_store.go"},
	{"act:typ:", "activity filter index by type", "internal/books/store/pebble_activity_filter_index.go"},

	// ── AI ──
	{"aijob:", "AI job rows", "internal/books/store/pebble_store_aijobs.go"},
	{"aijob_batch:", "AI job index by batch id", "internal/books/store/pebble_store_aijobs.go"},
	{"aijob_payload:", "AI job request payloads", "internal/books/store/pebble_store_aijobs.go"},
	{"aijournal:", "durable AI result journal (whisper, batch)", "internal/ai/resultjournal/journal.go"},
	{"aiscan:", "AI scan history, phases, results and artifacts (shared-DB namespace)", "internal/books/store/ai_scan_store.go"},

	// ── Auth, users, sessions ──
	{"abs_sess:", "Audiobookshelf-compat sessions", "internal/books/store/pebble_store_abssession.go"},
	{"admin_debug_edit:", "admin debug-edit undo images", "internal/server/handlers/admindebug/handler.go"},
	{"apikey:", "API keys", "internal/books/store/pebble_store_auth.go"},
	{"idx:", "secondary indexes for auth, users, sessions, playback, playlists and collections", "internal/books/store/pebble_store_auth.go"},
	{"invite:", "user invites", "internal/books/store/pebble_store_auth.go"},
	{"guestcftoken:", "per-guest Cloudflare service token records (token id + secret hash, never the secret)", "internal/books/store/pebble_store_guest_tokens.go"},
	{"inviteallow:", "SSO sign-in grants for emails of accepted invites", "internal/books/store/pebble_store_invite_delivery.go"},
	{"invitemail:", "books' delivery record of a core invite's e-mail (sent-at, recipient; never a token)", "internal/books/store/pebble_store_invite_mail.go"},
	{"feedback:", "reports sent with the feedback button and their delivery state (deleted 30 days after they were filed)", "internal/books/store/pebble_store_feedback.go"},
	{"guestpolicy:", "books' record of the Cloudflare guest-policy entries it added under core identity, one per address (user id, invite id, cf_added; never a token)", "internal/books/store/pebble_store_guest_policy.go"},
	{"guestpolicyout:", "outcome of the guest-policy sync per core invite id (status, short detail)", "internal/books/store/pebble_store_guest_policy.go"},
	{"acceptedinvite:", "books' record of an accepted invite under core identity, per invite id (user id, username, address, accept time, binding, grant, displaced ids; never a token)", "internal/books/store/pebble_store_invite_accepts.go"},
	{"oauthid:", "OAuth identities", "internal/books/store/oauth_identity.go"},
	{"role:", "roles", "internal/books/store/pebble_store_auth.go"},
	{"sess:", "web sessions", "internal/books/store/pebble_store_auth.go"},
	{"u:", "users", "internal/books/store/pebble_store_auth.go"},
	{"usermerge:journal:", "admin user-merge journals: every key written, with its before and after image (never pruned; the only way back)", "internal/books/store/user_merge.go"},

	// ── Authors, narrators, series, works ──
	{"author:", "author rows", "internal/books/store/pebble_store_authors.go"},
	{"author:name:", "author index by normalized name", "internal/books/store/pebble_store_name_index.go"},
	{"author_books:", "author to books index, credit-row source (one key per author and book)", "internal/books/store/pebble_store_author_books_index.go"},
	{"author_books_legacy:", "author to books index, Book.AuthorID source (one key per author and book)", "internal/books/store/pebble_store_author_books_index.go"},
	{"author_alias:", "author aliases and their indexes", "internal/books/store/pebble_store_authors.go"},
	{"author_asin:", "author index by Audible author ASIN, one key per ASIN", "internal/books/store/pebble_store_author_asin.go"},
	{"author_tag:", "author tags", "internal/books/store/pebble_store.go"},
	{"author_tag_idx:", "author tag reverse index", "internal/books/store/pebble_store.go"},
	{"author_tombstone:", "merged-away author id redirects", "internal/books/store/pebble_store_authors.go"},
	{"narrator:", "narrator rows", "internal/books/store/pebble_store_authors.go"},
	{"narrator_counter", "narrator id counter (single bare key)", "internal/books/store/pebble_store_authors.go"},
	{"narrator_fold:", "narrator index by fold key (case, accents, punctuation, spacing folded), one key per fold and narrator id", "internal/books/store/pebble_store_narrator_fold_index.go"},
	{"narrator_name:", "narrator index by normalized name", "internal/books/store/pebble_store_name_index.go"},
	{"publisher:", "publisher rows: name and the other spellings that mean it", "internal/books/store/pebble_store_publishers.go"},
	{"publisher_fold:", "publisher index by fold key (case, accents, punctuation, spacing folded), one key per spelling", "internal/books/store/pebble_store_publishers.go"},
	{"series:", "series rows", "internal/books/store/pebble_store_series.go"},
	{"series:name:", "series index by normalized name and author", "internal/books/store/pebble_store_name_index.go"},
	{"series_tag:", "series tags", "internal/books/store/pebble_store.go"},
	{"series_tag_idx:", "series tag reverse index", "internal/books/store/pebble_store.go"},
	{"work:", "work rows", "internal/books/store/pebble_store_works.go"},

	// ── Books ──
	{"alt_titles:", "alternate titles per book", "internal/books/store/pebble_store.go"},
	{"b:duration_map:", "per-book segment duration maps", "internal/books/store/pebble_store.go"},
	{"book:", "book rows (book:<ULID>) and the book:<index>: sub-families", "internal/books/store/pebble_store.go"},
	{"book:asin:", "book index by ASIN (multi-value)", "internal/books/store/pebble_store_isbn_index.go"},
	{"book:author:", "dead legacy index, swept by retention", "internal/maintenance/jobs/retention_and_hygiene.go"},
	{"book:hash:", "retired single-valued book index by file hash (deleted by the book-hash-index repair)", "internal/books/store/pebble_store_book_hash_index.go"},
	{"book:isbn10:", "book index by ISBN-10 (multi-value)", "internal/books/store/pebble_store_isbn_index.go"},
	{"book:isbn13:", "book index by ISBN-13 (multi-value)", "internal/books/store/pebble_store_isbn_index.go"},
	{"book:organizedhash:", "retired single-valued book index by organized file hash", "internal/books/store/pebble_store_book_hash_index.go"},
	{"book:originalhash:", "retired single-valued book index by original file hash", "internal/books/store/pebble_store_book_hash_index.go"},
	{"book:path:", "book index by file path", "internal/books/store/pebble_store.go"},
	{"book:series:", "dead legacy index, swept by retention", "internal/maintenance/jobs/retention_and_hygiene.go"},
	{"book:versiongroup:", "book index by version group", "internal/books/store/pebble_store.go"},
	{"book:work:", "book index by work", "internal/books/store/pebble_store.go"},
	{"book_atpath:", "books-at-path index", "internal/books/store/pebble_store_atpath_index.go"},
	{"book_atpath_undecodable:", "undecodable books-at-path markers", "internal/books/store/pebble_store_atpath_index.go"},
	{"book_authors:", "book to author links", "internal/books/store/pebble_store.go"},
	{"book_hash:", "book index by file hash (multi-value, one key per hash and book)", "internal/books/store/pebble_store_book_hash_index.go"},
	{"book_narrators:", "book to narrator links", "internal/books/store/pebble_store.go"},
	{"book_organizedhash:", "book index by organized file hash (multi-value)", "internal/books/store/pebble_store_book_hash_index.go"},
	{"book_originalhash:", "book index by original file hash (multi-value)", "internal/books/store/pebble_store_book_hash_index.go"},
	{"book_sig:", "book signatures", "internal/books/store/pebble_store_booksig.go"},
	{"book_tag:", "book tags", "internal/books/store/pebble_store.go"},
	{"book_ver:", "book version history snapshots (book_ver:<id>:<nanos>)", "internal/books/store/pebble_store.go"},
	{"blocked:hash:", "blocked file hashes", "internal/books/store/pebble_store_blocklist.go"},
	{"bv:", "book versions (torrent-backed)", "internal/books/store/pebble_store.go"},
	{"cover_text:", "cover OCR text records", "internal/covertext/covertext.go"},
	{"cover_text_book:", "cover OCR text index by book", "internal/covertext/covertext.go"},
	{"deferred_itunes:", "deferred iTunes updates; retained, no longer read or written (owner 2026-12-19: stored iTunes data stays)", "docs/agent-tasks/remove-itunes/TASK-04-drop-itunes-data.md"},
	{"ext_id:", "external id mappings", "internal/books/store/pebble_store_externalids.go"},
	{"held_import:", "files a scan left for later and books organize did not copy in, with the reason, for the Review page; a scan also reads which books waited for their details", "internal/books/store/held_import.go"},
	{"import_memo:", "small answers of the import path kept across a restart: the last list of unfinished torrents, when the audio check last measured a file again", "internal/books/store/held_import.go"},
	{"import_path:", "import paths", "internal/books/store/pebble_store_importpaths.go"},
	{"itunes:", "iTunes library fingerprints; retained, no longer read or written (owner 2026-12-19: stored iTunes data stays)", "docs/agent-tasks/remove-itunes/TASK-04-drop-itunes-data.md"},
	{"itunes_writeback:", "retired: the removed iTunes write-back's durable queue, held removes and status (itunes_writeback:q:, itunes_writeback:held:remove:, itunes_writeback:status); read and deleted only by the legacy cleanup", "internal/server/itunes_writeback_cleanup.go"},
	{"library:", "legacy library paths, migrated to import_path:", "internal/books/store/pebble_store.go"},
	{"merge_user_state_pending:", "pending user-state repairs after a merge", "internal/merge/pending_repair.go"},
	{"merge:combine-journal:", "book combine journal", "internal/merge/combine_journal.go"},
	{"merge:combine-retire:", "links a combine's absorbed shell to each retire op that retired it (one key per shell and op), so the combine's undo reverses the retire first", "internal/merge/retire_link.go"},
	{"merge:combine-undo-applied:", "a combine undo's applied record, written once its writes succeed and before the journal's status write; deleted once the journal reads undone", "internal/merge/combine_journal.go"},
	{"merge:group-redirect:", "where a group a merge emptied went (merge:group-redirect:<group> -> the group that took its members), for undo and restore", "internal/merge/group_redirect.go"},
	{"merge:sibling-journal:", "book merge sibling-move journals: the version-group siblings a merge moved, read by the sibling undo", "internal/merge/sibling_journal.go"},
	{"merge:survivor-reconcile:", "per-user markers that make a touched survivor's put-back safe to re-run", "internal/merge/combine_journal.go"},
	{"scanner:ai_parse_owed:", "books whose AI filename parse no endpoint answered, one per book, asked about again by books.library.ai-parse", "internal/scanner/ai_parse_owed.go"},
	{"scanner:ai_parse_single_fail:", "single-file AI parse give-up markers by path hash", "internal/scanner/ai_parse_giveup.go"},
	{"apply_refusal:", "structural refusals the cached-metadata batch apply remembers, one per book, with the fingerprint of the inputs that produced them", "internal/server/batch_apply_refusal.go"},
	{"metadata_cache:", "metadata provider response cache", "internal/books/store/pebble_store_metadata_cache.go"},
	{"ident:state:", "book identification state and reason per book (derived, rebuilt on boot)", "internal/books/store/ident_state.go"},
	{"ident:by:", "book identification membership by state, keys only plus a primary-scope byte", "internal/books/store/ident_state.go"},
	{"ident:dirty:", "book identification dirty set (epoch per book)", "internal/books/store/ident_state.go"},
	{"ident:meta:", "book identification index format marker", "internal/books/store/ident_state.go"},
	{"ident:reason:", "identification driver's reason per book with the question fingerprint it answers", "internal/books/store/ident_state.go"},
	{"metadata_change:", "metadata change records", "internal/books/store/pebble_store_metadata.go"},
	{"metadata_fetch_cache:", "metadata fetch cache per book and source", "internal/books/store/metadata_fetch_cache.go"},
	{"metadata_rejection:", "rejected metadata candidates", "internal/books/store/pebble_store_metadata.go"},
	{"metaupgrade:", "metadata upgrade sweep position across runs", "internal/books/store/pebble_store_operations.go"},
	{"metadata_state:", "per-field metadata state", "internal/books/store/pebble_store_metadata.go"},
	{"path_history:", "book path change history", "internal/books/store/pebble_store_scancache.go"},
	{"purge_pending_file:", "file removals a purge pass decided on and has not yet carried out, one per purged book", "internal/audiobooks/purge_pending_journal.go"},
	{"rejected_candidate:", "rejected batch metadata candidates", "internal/server/metadata_batch_candidates.go"},
	{"revert_settle_owed:", "operation reverts owed a settle pass (revert_settle_owed:#corrupt:<time>:<record> holds an undecodable record set aside)", "internal/audiobooks/revert_settle.go"},
	{"scan_fail:", "scan quarantine records by path hash", "internal/books/store/pebble_store_quarantine.go"},
	{"scan_left_alone:", "folders whose files without a record a scan left alone on purpose, with what it decided on; the walk does not queue them while that is unchanged", "internal/books/store/scan_left_alone.go"},
	{"scan_pending:", "folders awaiting deep scan", "internal/books/store/scan_pending.go"},
	{"scan_skip:", "audio files taken off their book on purpose, by path; scans leave them alone", "internal/books/store/scan_skip.go"},
	{"scan_identity_proposal:", "what a rescan read for an existing book's title, author, series and position, kept for the reviewed fixer maintenance.scan-proposed-identity instead of overwriting the row", "internal/books/store/scan_identity_proposal.go"},
	{"split_book_candidate:", "split-book dedup candidates", "internal/dedup/split_book_storage.go"},
	{"tombstone:", "deleted-book tombstones", "internal/books/store/pebble_store.go"},
	{"user_tag:", "user tags", "internal/books/store/pebble_store.go"},

	// ── Authority lists (internal/authority; rebuilt by maintenance.authority-build) ──
	{"ref_asin:", "authority lists: contributor ASIN to every name fold it was credited under", "internal/authority/authoritybuild/apply.go"},
	{"ref_ovr:", "authority lists: owner overrides for persons and publishers (never rebuilt)", "internal/authority/lookup.go"},
	{"ref_person:", "authority lists: known persons by name fold, with roles, tiers and contributor ASINs", "internal/authority/authoritybuild/apply.go"},
	{"ref_pub:", "authority lists: known publishers by name fold", "internal/authority/authoritybuild/apply.go"},
	{"ref_src:", "authority lists: per-source ingest ledger (item digest)", "internal/authority/authoritybuild/apply.go"},

	// ── Book files ──
	{"bf:", "book file segments", "internal/books/store/pebble_store.go"},
	{"bfs:", "book file segment index by book", "internal/books/store/pebble_store.go"},
	{"book_file:", "book file rows", "internal/books/store/pebble_store.go"},
	{"book_file_acoustid:", "book file index by AcoustID", "internal/books/store/pebble_store.go"},
	{"book_file_error:", "book file errors by path", "internal/books/store/pebble_book_file_errors.go"},
	{"book_file_errors_by_book:", "book file error index by book", "internal/books/store/pebble_book_file_errors.go"},
	{"book_file_gone:", "deleted book file markers", "internal/books/store/book_delete_owns_files.go"},
	{"book_file_hash:", "book file index by hash", "internal/books/store/pebble_store.go"},
	{"book_file_id:", "book file index by id", "internal/books/store/pebble_store.go"},
	{"book_file_orig_hash:", "book file index by original hash", "internal/books/store/pebble_store.go"},
	{"book_file_path:", "book file index by path CRC", "internal/books/store/pebble_store.go"},
	{"book_file_pid:", "book file index by iTunes persistent id", "internal/books/store/pebble_store.go"},
	{"chapters:", "per-book chapter lists", "internal/books/store/pebble_store_chapters.go"},
	{"outcome:", "per-book outcome ledger: latest entry per stage, the recent failure rows, and the failed-at-stage index (NOT the opchange journal: older rows fold into outcomearchive:)", "internal/outcomes/ledger.go"},
	{"outcomearchive:", "per-book, per-stage archive of the folded older outcome failures: one compressed record holding every entry, summary header first", "internal/outcomes/archive.go"},
	{"file_prov:", "file provenance records", "internal/books/store/pebble_file_provenance.go"},
	{"file_prov_hash:", "file provenance index by hash", "internal/books/store/pebble_file_provenance.go"},
	{"file_prov_orphan:", "orphaned file provenance records", "internal/books/store/pebble_file_provenance.go"},
	{"file_prov_seq:", "file provenance sequence index", "internal/books/store/pebble_file_provenance.go"},
	{"pending_file_op:", "pending file operations for crash recovery", "internal/server/file_io_pool.go"},

	// ── Catalog ──
	{"cat:", "catalog entries", "internal/books/store/catalog_entry_store.go"},
	{"cat_author:", "catalog index by author", "internal/books/store/catalog_entry_store.go"},
	{"cat_author_state:", "catalog per-author harvest state", "internal/books/store/catalog_entry_store.go"},
	{"cat_eg:", "catalog entry groups", "internal/books/store/catalog_entry_store.go"},
	{"cat_egkey:", "catalog entry group keys", "internal/books/store/catalog_entry_store.go"},
	{"cat_hv:", "catalog harvest records", "internal/books/store/catalog_entry_store.go"},
	{"cat_id:", "catalog index by id", "internal/books/store/catalog_entry_store.go"},
	{"cat_pid:", "catalog index by provider id", "internal/books/store/catalog_entry_store.go"},
	{"cat_raw:", "catalog raw provider payloads", "internal/books/store/catalog_entry_store.go"},
	{"cat_series:", "catalog index by series", "internal/books/store/catalog_entry_store.go"},
	{"cat_stale:", "catalog staleness index", "internal/books/store/catalog_entry_store.go"},

	// ── Master lists (uploaded read-status / ISBN / ASIN lists) ──
	{"mlist:list:", "master-list uploads: one metadata row per list", "internal/books/store/master_list_store.go"},
	{"mlist:row:", "master-list rows, one per input row, in input order", "internal/books/store/master_list_store.go"},
	{"mlist:elsewhere:", "read-elsewhere records: books a master list says the owner has read or owns that the library does not hold", "internal/books/store/master_list_elsewhere.go"},

	// ── Decisions (internal/decisions): owner rejects/approves, never pruned ──
	{"decision:ent:", "decision history index by entity (never pruned)", "internal/decisions/store.go"},
	{"decision:mb:", "decision veto membership rows for rejected sets over 50 entities (never pruned)", "internal/decisions/store.go"},
	{"decision:op:", "decision history index by op kind, export order (never pruned)", "internal/decisions/store.go"},
	{"decision:pe:", "decision pair-edge veto index, one row per rejecting record (never pruned)", "internal/decisions/store.go"},
	{"decision:r:", "decision log: one labelled example per owner decision (never pruned)", "internal/decisions/store.go"},
	{"decision:va:", "decision live-reject index: one row per active or reopened reject, what the veto snapshot scans (never pruned)", "internal/decisions/store.go"},
	{"decision:v:", "decision verdicts: current reject state of each proposal (never pruned)", "internal/decisions/store.go"},

	// ── Dedup and embeddings (EmbeddingStore shares the main DB) ──
	{"dedup:", "dedup engine state", "internal/books/store/embedding_store.go"},
	{"dedup:automerge:", "dedup auto-merge journal", "internal/books/store/dedup_automerge_journal.go"},
	{"dedup:e:", "dedup candidate index by entity", "internal/books/store/embedding_store.go"},
	{"dedup:label:", "dedup labels", "internal/books/store/dedup_label.go"},
	{"dedup:lbe:", "dedup label index by entity", "internal/books/store/dedup_label.go"},
	{"dedup:p:", "dedup candidate pair index", "internal/books/store/embedding_store.go"},
	{"dedup:r:", "dedup candidate records", "internal/books/store/embedding_store.go"},
	{"dedup:s:", "dedup candidate index by status", "internal/books/store/embedding_store.go"},
	{"dedup_check_pending:", "books owed a duplicate check after an import or a rename, by book id", "internal/dedup/check_queue.go"},
	{"dedup_candidate:", "legacy dedup candidates, read by quick queries", "internal/books/store/pebble_quick_queries.go"},
	{"emb:", "embeddings", "internal/books/store/embedding_store.go"},
	{"emb:c:", "embedding cache", "internal/books/store/embedding_store.go"},
	{"emb:v:", "embedding vectors", "internal/books/store/embedding_store.go"},

	// ── Fingerprints ──
	{"fpidx:", "fingerprint LSH index", "internal/books/store/pebble_store.go"},
	{"fpidx_meta:", "fingerprint LSH index metadata", "internal/books/store/pebble_store.go"},
	{"fpwin:", "windowed fingerprints", "internal/books/store/fingerprint_window.go"},
	{"fpwin_fail:", "windowed fingerprint failures", "internal/books/store/fingerprint_window.go"},
	{"fpwinidx:", "window-print band index (one row per band key and file)", "internal/books/store/fingerprint_window.go"},
	{"fpwinidx_meta:", "window-print band index member lists", "internal/books/store/fingerprint_window.go"},

	// ── Metrics, counters, settings, system ──
	{"asinbackfill:", "ASIN/ISBN backfill per-book miss markers", "internal/plugins/metafetch/asin_backfill.go"},
	{"counter:", "id counters", "internal/books/store/pebble_store.go"},
	{"cursor:", "export cursors", "internal/books/store/pebble_file_provenance.go"},
	{"met:", "metrics store", "internal/books/store/pebble_metrics_store.go"},
	{"pcache:", "shared metadata provider answers, keyed by question (P1) or product id (P2)", "internal/books/store/metadata_fetch_cache.go"},
	{"pcache:asin:", "shared provider product lookups by provider and ASIN (P2), positive and negative", "internal/books/store/metadata_fetch_cache.go"},
	{"pcache:book:", "per-book pointer rows: the shared P1 keys a book's questions map to, for the Search again bust", "internal/books/store/metadata_fetch_cache.go"},
	{"pcache:q:", "shared provider answers by provider, endpoint and normalized-question hash (P1), including empty answers", "internal/books/store/metadata_fetch_cache.go"},
	{"pref:", "per-user preferences", "internal/books/store/pebble_store_preferences.go"},
	{"pref:_system:", "the _system user's records (other than the sub-families below)", "internal/books/store/pebble_store_preferences.go"},
	{"pref:_system:apply_rename_failure:", "durable organizer apply-rename failure records", "internal/organizer/apply_failure.go"},
	{"pref:_system:itunes_clone_record:", "iTunes clone-into-library records", "internal/plugins/maintenance/itunes_clone_into_library.go"},
	{"pref:_system:organize_collision_skip:", "durable organize collision-skip records", "internal/organizer/apply_failure.go"},
	{"pref:_system:outbox:writeback:", "tag write-back outbox (removed; purged once at startup)", "internal/server/itunes_writeback_cleanup.go"},
	{"pref:_system:pipeline_checkpoint:", "organizer per-book phase checkpoints", "internal/organizer/checkpoint.go"},
	{"pref:_system:rename_path_write_failure:", "rename path-write failure records", "internal/organizer/rename_path_failure.go"},
	{"preference:", "global preferences", "internal/books/store/pebble_store_preferences.go"},
	{"provider_daily_budget:", "HEAD's metadata provider daily lookup counts (retired at the F7-09 flip: the quota is core's gate's, and M6 drains these rows)", "internal/books/cutover/m6/step.go"},
	{"provider_throttle:", "HEAD's metadata provider throttles (retired at the F7-09 flip: holds are core's gate's, and M6 drains these rows)", "internal/books/cutover/m6/step.go"},
	{"quick_query_cache:", "quick query result cache", "internal/books/store/pebble_quick_queries.go"},
	{"setting:", "settings", "internal/books/store/settings.go"},
	{"setting:repairs_last_apply_op:", "last repairs apply op per fixer", "internal/server/handlers/repairs/handler.go"},
	{"setting:repairs_last_completed_plan_op:", "newest COMPLETED repairs plan op per fixer (written by the repairs.plan op, recordCompletedPlan; it only moves when a plan has stored all its rows)", "internal/plugins/maintenance/repairs_ops.go"},
	{"setting:repairs_last_plan_op:", "last repairs plan op per fixer (also written by the repairs.apply op's replanAfterApply in internal/plugins/maintenance/repairs_ops.go, for the refresh plan an apply starts)", "internal/server/handlers/repairs/handler.go"},
	{"stats:", "cached library, transcribe and playback stats", "internal/books/store/pebble_store.go"},
	{"system:", "system flags and markers", "internal/books/store/pebble_store_atpath_index.go"},
	{"system:backfill:", "backfill completion markers and cursors", "internal/books/store/pebble_store_atpath_index.go"},
	{"system:census:", "last exact db census and its run progress", "internal/books/store/census_exact.go"},
	{"versions:trash_cleanup:merge_stop_streak", "one bare key: the consecutive nights the trash cleanup stopped for the merge lock (a decimal integer)", "internal/versions/lifecycle.go"},

	// ── Operations ──
	{"op:", "retired: legacy op dedup and completion records", "internal/books/store/retired_run_keys.go"},
	{"op:batch:", "retired: op batch membership", "internal/books/store/retired_run_keys.go"},
	{"op:completion:", "retired: op completion records per subject", "internal/books/store/retired_run_keys.go"},
	{"op:deprev:", "retired: op dependency revisions per subject", "internal/books/store/retired_run_keys.go"},
	{"op_result:", "per-book operation results (retired by the tasks flip; new results go to taskresult:)", "internal/books/store/pebble_store_operations.go"},
	{"opchange:", "operation change journal", "internal/books/store/pebble_store_operations.go"},
	{"opchange_by_book:", "operation change index by book", "internal/books/store/pebble_store_opchange_index.go"},
	{"opchange_by_list:", "operation change index by list (carry rows of collections and playlists)", "internal/books/store/pebble_store_opchange_list_index.go"},
	{"opchange_overlong:", "overlong-suffix operation change markers (rows that cannot be indexed; keep the by-book index untrusted)", "internal/books/store/pebble_store_opchange_index.go"},
	{"opchange_undecodable:", "undecodable operation change markers", "internal/books/store/pebble_store_opchange_index.go"},
	{"operation:", "v1 operation rows", "internal/books/store/pebble_store_operations.go"},
	{"operationlog:", "v1 operation logs", "internal/books/store/pebble_store_operations.go"},
	{"opstate:", "v1 operation state (checkpoints; retired by the tasks flip, drained by M4)", "internal/books/store/pebble_store_operations.go"},
	{"opsummary:", "v1 operation summaries (retired by the tasks flip)", "internal/books/store/pebble_store_operations.go"},
	{"opv2:", "retired: operations v2", "internal/books/store/retired_run_keys.go"},
	{"candreview:", "candidate review decisions by fetch run and book", "internal/books/store/pebble_store_operations.go"},
	{"taskresult:", "per-book task run results (taskresult:<run id>:<book id>), between the tasks flip and books.level-5; retired by the side-records step (TASK-08i), which made them core run rows", "internal/books/store/pebble_store_operations.go"},
	{"taskstate:", "task run state blobs (taskstate:<run id>[:params]), between the tasks flip and books.level-5; retired by the side-records step (TASK-08i), which made open runs' state named core checkpoints", "internal/books/store/pebble_store_operations.go"},
	{"tasksummary:", "legacy task run summaries; retired and deleted by the side-records step (TASK-08i, decision D3: never read)", "internal/books/store/pebble_store_operations.go"},
	{"opv2:act:", "retired: operations v2 active set", "internal/books/store/retired_run_keys.go"},
	{"opv2:def:", "retired: operations v2 definitions", "internal/books/store/retired_run_keys.go"},
	{"opv2:done:", "retired: timeline index by completed_at nanos (TASK-A5)", "internal/books/store/retired_run_keys.go"},
	{"opv2:err:", "retired: operations v2 errors", "internal/books/store/retired_run_keys.go"},
	{"opv2:log:", "retired: operations v2 logs", "internal/books/store/retired_run_keys.go"},
	{"opv2:op:", "retired: operations v2 rows", "internal/books/store/retired_run_keys.go"},
	{"opv2:open:", "retired: timeline index: op not completed (TASK-A5)", "internal/books/store/retired_run_keys.go"},
	{"opv2:q:", "retired: operations v2 queue", "internal/books/store/retired_run_keys.go"},
	{"opv2:row:", "retired: blob rows owned by an operation (a repairs plan's rows), OpRowStore", "internal/books/store/retired_run_keys.go"},
	{"opv2:rowix:", "retired: per-row index of the opv2:row: set (class, skip kind), scanned without the rows", "internal/books/store/retired_run_keys.go"},
	{"opv2:state:", "retired: operations v2 resume state", "internal/books/store/retired_run_keys.go"},
	{"opv2:strike:", "retired: operations v2 failure strikes", "internal/books/store/retired_run_keys.go"},
	{"opv2:wait:", "retired: waiting-deps index: op Status == waiting_deps (STARTUP-GC-WAIT-INDEX)", "internal/books/store/retired_run_keys.go"},
	{"opv3:", "retired: operations v3 (05-PR4): runs, indexes, audit trail, chunk ledger", "internal/books/store/retired_run_keys.go"},
	{"opv3:ckpt:", "retired: operations v3 run checkpoints (phase, task state, lease table, migrated opv2:state: bytes)", "internal/books/store/retired_run_keys.go"},
	{"opv3:def:", "retired: operations v3 snapshots of removed defs", "internal/books/store/retired_run_keys.go"},
	{"opv3:evt:", "retired: operations v3 state-machine audit trail", "internal/books/store/retired_run_keys.go"},
	{"opv3:intent:", "retired: operations v3 write-ahead intents", "internal/books/store/retired_run_keys.go"},
	{"opv3:item:", "retired: operations v3 failed/skipped item outcomes (capped per run)", "internal/books/store/retired_run_keys.go"},
	{"opv3:ix:def:", "retired: operations v3 index: runs by def", "internal/books/store/retired_run_keys.go"},
	{"opv3:ix:done:", "retired: operations v3 index: timeline by completed_at", "internal/books/store/retired_run_keys.go"},
	{"opv3:ix:parent:", "retired: operations v3 index: pipeline children", "internal/books/store/retired_run_keys.go"},
	{"opv3:ix:state:", "retired: operations v3 index: exact census per state", "internal/books/store/retired_run_keys.go"},
	{"opv3:ledger:", "retired: operations v3 chunk ledgers", "internal/books/store/retired_run_keys.go"},
	{"opv3:log:", "retired: operations v3 run logs", "internal/books/store/retired_run_keys.go"},
	{"opv3:mark:", "retired: operations v3 keys an op marked with rc.Mark (a Fixer's applied rows), per run", "internal/books/store/retired_run_keys.go"},
	{"opv3:meta:", "retired: operations v3 per-state/per-def counters", "internal/books/store/retired_run_keys.go"},
	{"opv3:prog:", "retired: operations v3 run progress, checkpoint stamp and synced opv2 row hash (the small half of a run record)", "internal/books/store/retired_run_keys.go"},
	{"opv3:q:", "retired: operations v3 dispatch queue", "internal/books/store/retired_run_keys.go"},
	{"opv3:rowmark:", "retired: operations v3 per-row Fixer apply markers, written as each row's Apply returns (05-PR5b)", "internal/books/store/retired_run_keys.go"},
	{"opv3:run:", "retired: operations v3 run records", "internal/books/store/retired_run_keys.go"},
	{"opv3:sched:", "retired: operations v3 schedule state (written by 05-PR8)", "internal/books/store/retired_run_keys.go"},
	{"opv3:snap:", "retired: operations v3 frozen item-key pages; opv3:snap:{op}:chunks (chunk offsets) sorts inside each run's range", "internal/books/store/retired_run_keys.go"},
	{"syslog:", "system log entries", "internal/books/store/pebble_store_activity.go"},

	// ── Playback, playlists, sync ──
	{"bookmark:", "bookmarks", "internal/books/store/pebble_store_bookmarks.go"},
	{"col:", "collections", "internal/books/store/pebble_store_collections.go"},
	{"playe:", "playback events", "internal/books/store/pebble_store_playback.go"},
	{"playlist:", "playlists", "internal/books/store/pebble_store_playlists.go"},
	{"playlistitem:", "playlist items", "internal/books/store/pebble_store_playlists.go"},
	{"playp:", "playback progress", "internal/books/store/pebble_store_playback.go"},
	{"sync_alias_use:", "sync alias use records", "internal/books/store/pebble_store_sync_alias_use.go"},
	{"sync_alias_use_seeded:", "sync alias use seeded markers", "internal/books/store/pebble_store_sync_alias_use.go"},
	{"sync_alias_use_seed_cutoff", "sync alias seed cutoff (single bare key)", "internal/books/store/pebble_store_sync_alias_use.go"},
	{"sync_file:", "sync file lookups", "internal/books/store/pebble_store_syncfile.go"},
	{"sync_item:", "sync item ids", "internal/books/store/pebble_store_syncid.go"},
	{"ubs:", "user book state", "internal/books/store/pebble_store_playback.go"},
	{"upl:", "user playlists", "internal/books/store/pebble_store_playlists.go"},
	{"upos:", "user playback positions per segment", "internal/books/store/pebble_store_playback.go"},

	// ── Review and tags ──
	{"candfb:", "metadata-candidate thumbs-up/down labels (scoring training data)", "internal/books/store/candidate_feedback.go"},
	{"review_item:", "review items and their indexes", "internal/books/store/review_store.go"},
	{"tag_idx:", "tag reverse index", "internal/books/store/pebble_store.go"},
}

// KeyFamilies returns a copy of the registry, sorted by prefix.
func KeyFamilies() []KeyFamily {
	out := make([]KeyFamily, len(keyFamilies))
	copy(out, keyFamilies)
	sort.Slice(out, func(i, j int) bool { return out[i].Prefix < out[j].Prefix })
	return out
}

// keyRange is one piece of the key-space partition. Lo is inclusive, Hi is
// exclusive; a nil Lo means "from the start", a nil Hi means "no upper bound".
type keyRange struct {
	Family string
	Lo, Hi []byte
}

// keyFamilyRanges partitions the WHOLE key space into sorted, gap-free,
// non-overlapping ranges. Each family's own range is
// [prefix, prefixUpperBound(prefix)) minus its direct children's ranges, so a
// parent can yield several pieces. Every gap between top-level families is a
// range with Family "(unregistered)", including the head [nil, first) and the
// tail [endOfLast, nil). Zero-width pieces are dropped.
func keyFamilyRanges(fams []KeyFamily) []keyRange {
	type node struct {
		prefix string
		kids   []*node
	}
	sorted := make([]string, 0, len(fams))
	seen := make(map[string]bool, len(fams))
	for _, f := range fams {
		if f.Prefix == "" || seen[f.Prefix] {
			continue
		}
		seen[f.Prefix] = true
		sorted = append(sorted, f.Prefix)
	}
	sort.Strings(sorted)

	nodes := make(map[string]*node, len(sorted))
	root := &node{prefix: unregisteredFamily}
	for _, p := range sorted {
		nodes[p] = &node{prefix: p}
	}
	// Ascending order means every child is attached after its parent and each
	// kids list stays sorted. The direct parent is the longest other
	// registered prefix that is a proper prefix of p.
	for _, p := range sorted {
		parent := root
		best := -1
		for _, q := range sorted {
			if q != p && len(q) > best && strings.HasPrefix(p, q) {
				parent, best = nodes[q], len(q)
			}
		}
		parent.kids = append(parent.kids, nodes[p])
	}

	var out []keyRange
	// emit walks one node. loInf/hiInf mark the open ends of the key space.
	var emit func(n *node, lo, hi []byte, hiInf bool)
	emit = func(n *node, lo, hi []byte, hiInf bool) {
		cursor, cursorInf := lo, false
		for _, k := range n.kids {
			klo := []byte(k.prefix)
			khi := prefixUpperBound(klo)
			if bytes.Compare(cursor, klo) < 0 {
				out = append(out, keyRange{Family: n.prefix, Lo: cursor, Hi: klo})
			}
			emit(k, klo, khi, khi == nil)
			cursor, cursorInf = khi, khi == nil
		}
		if cursorInf {
			return
		}
		if hiInf || bytes.Compare(cursor, hi) < 0 {
			out = append(out, keyRange{Family: n.prefix, Lo: cursor, Hi: hi})
		}
	}
	emit(root, nil, nil, true)
	return out
}
