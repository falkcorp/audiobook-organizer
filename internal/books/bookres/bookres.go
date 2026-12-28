// file: internal/books/bookres/bookres.go
// guid: 56bbb3ad-7cb3-4962-a476-26ea63bdc9ba

// Package bookres is the vocabulary of books resources: the names a task kind's
// Effects and the write gate use for what a job reads or writes. The strings are
// stored with runs and compared by core, so a value never changes.
package bookres

// Resource names a logical table (or other shared state) an op reads or
// writes. The v2 names are kept so the executor maps each one 1:1 by name to
// its write-set gate.
type Resource string

// Resources. The first nine are v2's set; the rest are what v2 ops wrote
// without a name. Every name an Effects declaration uses must be one of these
// constants; do not coin a catch-all.
const (
	Books            Resource = "books"
	BookFiles        Resource = "book_files"
	Authors          Resource = "authors"
	Series           Resource = "series"
	ReviewItems      Resource = "review_items"
	Embeddings       Resource = "embeddings"
	Operations       Resource = "operations"
	Catalog          Resource = "catalog"
	FingerprintIndex Resource = "fingerprint_index"

	Settings    Resource = "settings"
	Activity    Resource = "activity"
	Files       Resource = "files" // bytes on disk
	ExternalIDs Resource = "external_ids"
	UserState   Resource = "user_state"
	// MetadataCache is the metadata rows keyed by one book: the candidate
	// row metadata_cache:<id> (and the stale or ASIN stamp a book write puts on
	// it), the per-source fetch rows metadata_fetch_cache:<id>:<source>, and the
	// book's provider-answer pointer row pcache:book:<id>. Every one belongs to
	// exactly one book, so the book's lock (internal/booklock) covers it and a
	// kind that locks each book it writes declares it PerItem. The rows shared
	// across books are ProviderAnswers.
	MetadataCache Resource = "metadata_cache"
	FieldStates   Resource = "field_states"

	// Indexes is the store's ident: rows (the identity index,
	// ident:state/by/dirty/reason/meta): the derived state the identification
	// driver reads. That is the whole definition, and it is exactly what the
	// maintenance writer table (internal/maintenance/resources/resources.go)
	// uses it for in every group (F5-07, F5-09, F5-10, F5-11): a method declares
	// `indexes` when it can stage ident: rows, whether an ident-index rebuild or
	// a book write does it. It does NOT name the search index or the in-memory
	// (memdb) read model: those follow the store's own commits and no kind
	// declares them. Row-family secondary indexes kept in a row's own batch
	// (book_atpath:, book_hash:, book_file_acoustid:, author_books:, path and
	// version-group indexes) are NOT indexes: they belong to the row family's
	// resource (books, book_files, authors). The retired author_books_legacy:
	// family (F5-18j: no build stages or reads it) is authors too, which is what
	// maintenance.author-books-legacy-retire declares when it deletes the rows.
	Indexes Resource = "indexes"

	// AIJournal is the durable AI result journal (aijournal:<kind>:<key>
	// keys, internal/ai/resultjournal): whisper and batch results kept so a
	// restart does not pay for them twice. No other constant names it: it is
	// not the undo journal (Operations) and not a metadata cache.
	AIJournal Resource = "ai_journal"
	// AuthorityLists is the authority lists (ref_person:, ref_pub:,
	// ref_asin:, ref_src: and ref_ovr: keys, internal/authority): reference
	// names rebuilt from the library export, plus the owner overrides. It is not
	// Catalog, which is the author catalog (cat:* keys).
	AuthorityLists Resource = "authority_lists"
	// SyncIdentity is the cross-device sync identity (sync ids and their
	// pointers on book rows), as F5-01's backfill-sync-ids writes it.
	SyncIdentity Resource = "sync_identity"
	// Metrics is the Pebble metrics store (time-series rows with a TTL).
	Metrics Resource = "metrics"
	// CoverText is the cover-text store (cover_text:<sha256> records and the
	// cover_text_book:<book id> index, internal/covertext) that the cover-text
	// read kind writes. No F5-06 kind uses it; F5-08 switches to it.
	CoverText Resource = "cover_text"
	// FileProvenance is the file provenance ledger (file_prov:, file_prov_hash:,
	// file_prov_orphan: and file_prov_seq: keys, internal/books/store) that the
	// provenance capture/export kinds and the quarantine path write. No F5-06
	// kind uses it; the siblings that write it switch to it.
	FileProvenance Resource = "file_provenance"
	// AuxStores is books' two auxiliary Pebble stores: the AI scan database
	// and the OpenLibrary cache, each opened apart from the main store (their
	// own compaction counters, internal/plugins/maintenance StoreOptimizer).
	// Only books.maintenance.aux-store-compact (F5-03) writes it, by compacting
	// them. It is not MetadataCache, which is the cached lookup rows, nor the
	// main store's own resources.
	AuxStores Resource = "aux_stores"
	// AIScans is the AI scan store (ai_scans: the phases, chunks and
	// proposals of an author scan); the AI author scan writes it and the
	// scan-apply op consumes it. F5-13 coined it for the two server kinds.
	AIScans Resource = "ai_scans"
	// Collections is the dynamic-collection member lists that
	// collections.refresh-relative-dynamic rebuilds. HEAD's def named it as a
	// literal; F5-13 gives it a constant.
	Collections Resource = "collections"
	// SplitBookCandidates is the split-book candidate store
	// (split_book_candidate:<id> rows, internal/dedup/split_book_storage.go): the
	// clusters of one-book-per-chapter books the split-book scan saves and the
	// bulk merge deletes once a cluster is merged. They share the main Pebble
	// keyspace with the embedding rows but are not Embeddings (dedup pair
	// candidates and labels).
	SplitBookCandidates Resource = "split_book_candidates"
	// ASINMisses is the ASIN backfill's lookup-miss markers
	// (asinbackfill:miss:<book id> and asinbackfill:isbnmiss:<book id> rows,
	// internal/plugins/metafetch): one row per book whose Audible lookup came back
	// empty, written so the next run skips it. They are not MetadataCache (the
	// cached lookup responses, pcache: rows) and not ExternalIDs (a found ASIN).
	ASINMisses Resource = "asin_misses"
	// Users is the account rows (user:<id> and their status, roles and
	// merged-into marks, internal/books/store). F5-12 coined it for
	// books.maintenance.user-merge, which retires the merged-away account.
	Users Resource = "users"
	// AuthCredentials is what signs an account in besides its password: API
	// keys, OAuth identities and invites with their grants, plus the owner-index
	// rows that find them (apikey:<user id>:..., oauthid:<user id>:...). The
	// user merge re-owns all of them. It is not UserState (listening state and
	// preferences).
	AuthCredentials Resource = "auth_credentials"
	// AuthSessions is the signed-in sessions of an account, web and
	// Audiobookshelf: the user merge revokes the merged-away account's.
	AuthSessions Resource = "auth_sessions"
	// LibraryScan is a library scan's claim on itself, not a table: the one
	// ref the scan kinds put in their dispatch write set (Common.Subjects)
	// instead of every table they touch, so scans serialize with each other
	// and never hold unrelated jobs in the queue (internal/server
	// libraryScanSubjects). No store method stamps it.
	LibraryScan Resource = "library_scan"
	// ScanPending holds folder claims separate from catalog book writes.
	ScanPending Resource = "scan_pending"
	// MetafetchBackfill is the per-book metafetch backfills' claim on
	// themselves, not a table: the one ref books.metafetch.asin-backfill,
	// description-, genre-, explicit-backfill and audible-fill put in their
	// dispatch write set (Common.Subjects), so they serialize with each other
	// (one library walk against Audible at a time) and never hold other
	// book-writing jobs in the queue for the hours a walk runs
	// (internal/plugins/metafetch backfillSubjects). No store method stamps it.
	MetafetchBackfill Resource = "metafetch_backfill"
	// ProviderAnswers is the shared provider-answer cache rows keyed by the
	// question, not by a book: pcache:q:<provider>:<endpoint>:<hash> (an answer
	// to a search) and pcache:asin:<provider>:<ASIN> (a product looked up by id),
	// internal/books/store/metadata_fetch_cache.go. Two books that ask the same
	// question share one row, so no book's lock covers it and its writers hold it
	// for the whole run. It is not MetadataCache, which is the rows keyed by a
	// book (metadata_cache:<id>, metadata_fetch_cache:<id>:<source> and the
	// book's pointer row pcache:book:<id>) and which a kind that locks each book
	// it writes declares PerItem.
	ProviderAnswers Resource = "provider_answers"
)

// All is every Resource above, in declaration order: the whole resource
// vocabulary books declares (Registrar.Resources) and the write set of a task
// that may write anything (books.operations.revert). A fresh slice every call.
func All() []Resource {
	return []Resource{
		Books,
		BookFiles,
		Authors,
		Series,
		ReviewItems,
		Embeddings,
		Operations,
		Catalog,
		FingerprintIndex,
		Settings,
		Activity,
		Files,
		ExternalIDs,
		UserState,
		MetadataCache,
		FieldStates,
		Indexes,
		AIJournal,
		AuthorityLists,
		SyncIdentity,
		Metrics,
		CoverText,
		FileProvenance,
		AuxStores,
		AIScans,
		Collections,
		SplitBookCandidates,
		ASINMisses,
		Users,
		AuthCredentials,
		AuthSessions,
		LibraryScan,
		ScanPending,
		MetafetchBackfill,
		ProviderAnswers,
	}
}
