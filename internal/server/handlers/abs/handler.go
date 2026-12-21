// file: internal/server/handlers/abs/handler.go
// guid: fb0271c6-3a49-4d85-9e13-8c507b2ad64f

// Package abs implements the Audiobookshelf-compatible auth surface (design spec
// Phase 1): GET /ping, GET /status, POST /login, POST /auth/refresh, POST /logout,
// GET /api/me, GET /api/me/sessions and DELETE /api/me/sessions/:id.
//
// These routes are UNVERSIONED and live on their own top-level router group, not
// under /api/v1 (spec §3.6). Two consequences drive the design:
//
//   - Every route must be REGISTERED explicitly. The SPA is served from a NoRoute
//     catch-all, so an ABS path we forget answers 200 with index.html — and a 200
//     carrying HTML is fatal to both target clients' decoders (§1.8.6).
//   - The group has its own fail-closed identity middleware. It does NOT inherit the
//     fail-open Cloudflare-Access behaviour used on /api/v1, where an unverifiable
//     assertion falls through to a second gate. Here there is no second gate.
//
// The existing auth paths — `abk_` API keys, browser `sess:` sessions, OAuth, and the
// /api/v1 Cloudflare-Access middleware — are untouched. This package only adds.
package abs

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/absauth"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/falkcorp/audiobook-organizer/internal/syncapi/progress"
	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/gin-gonic/gin"
	"github.com/oklog/ulid/v2"
	"golang.org/x/sync/singleflight"

	"github.com/falkcorp/audiobook-organizer/internal/searchcache"
)

// ABSUserStore ABSUserStore reads the user rows the ABS auth flow touches. Its only
// write is the conditional rehash (database.PebbleStore.RehashUserPassword): a
// blind UpdateUser from login's copy of the user could land after a concurrent
// password change or deactivation and undo it.
type ABSUserStore interface {
	GetUserByID(id string) (*database.User, error)
	GetUserByUsername(username string) (*database.User, error)
	RehashUserPassword(userID, verifiedHash, algo, hash string) (bool, error)
}

// ABSSessionReader ABSSessionReader looks up Audiobookshelf sessions -- by id, by refresh-token hash, or all of a user's.
type ABSSessionReader interface {
	GetABSSession(id string) (*database.ABSSession, error)
	GetABSSessionByRefreshHash(hash string) (*database.ABSSession, error)
	ListABSSessionsForUser(userID string) ([]database.ABSSession, error)
}

// ABSSessionWriter ABSSessionWriter creates, updates and revokes Audiobookshelf sessions. Revocation is on the write side because it mutates the row rather than deleting it.
type ABSSessionWriter interface {
	CreateABSSession(session *database.ABSSession) error
	UpdateABSSession(session *database.ABSSession) error
	RevokeABSSession(id string) error
	RevokeAllABSSessionsForUser(userID string) (int, error)
}

// Store is the narrow slice of the database the ABS auth surface needs.
//
// Declared here rather than added to database.Store so no shared interface file has
// to change; *database.PebbleStore satisfies it via pebble_store_abssession.go.
//
// Split into the 3 interfaces above on 2026-08-18. This name is retained as
// their composition so the method set is byte-identical and no consumer moves; the
// type checker proves it.
type Store interface {
	ABSUserStore
	ABSSessionReader
	ABSSessionWriter
}

// UserDataProvider supplies the user-scoped payload that Phase 6 owns.
//
// MediaProgress MUST return the user's COMPLETE progress list. §1.8.1: AudioBooth's
// syncFromAPI DELETES every local progress row whose bookID is absent from the
// server's list, sparing only the currently-playing book. Returning a truncated or
// paginated list therefore destroys the user's listening positions on every
// home-screen refresh. An implementation that cannot produce the complete list must
// return an error, never a partial slice — this handler turns an error into a 5xx
// rather than a lying 200.
type UserDataProvider interface {
	MediaProgress(userID string) ([]any, error)
	// MediaProgressDisplay is MediaProgress for surfaces that only DISPLAY the
	// rows and feed no client sync (the Continue Listening shelf): the same rows,
	// but a row that cannot be rendered is logged and skipped rather than failing
	// the list. Never use it for anything a client syncs from: a short list there
	// deletes the user's progress (see above).
	MediaProgressDisplay(userID string) ([]any, error)
	// ClientMediaProgress is MediaProgress plus one row per merge-loser alias
	// id of each item with progress: the list every CLIENT-FACING response
	// carries (userPayload). Server-side consumers (browse filters, sorts) use
	// MediaProgress, which has exactly one row per stored book.
	ClientMediaProgress(userID string) ([]any, error)
	Bookmarks(userID string) ([]any, error)

	// MediaProgressFor renders the single (user, book) row that GET
	// /api/me/progress/:id serves, reporting ok=false when the user has never
	// started the book (real ABS answers 404 there).
	//
	// It exists so the single-item body is produced by the SAME renderer as the
	// list rather than by a parallel one. Clients compare the two for the same
	// book — AudioBooth resolves conflicts on `lastUpdate` with strict `>` after
	// truncating to whole seconds — so two renderers that drift by a field or a
	// rounding step turn into a book that will not stop re-syncing.
	//
	// libraryItemID is the id the client addressed; the row is rendered under
	// it (a merge loser's id echoes back, not the canonical one). "" renders
	// the canonical id.
	MediaProgressFor(userID, bookID, libraryItemID string) (any, bool, error)

	// ListenedSeconds is the user's total listened time across every book they
	// have touched. It backs GET /api/me/listening-stats.
	//
	// Enumeration lives here rather than in the handler because this provider
	// already owns the ONE user-keyed prefix scan that makes a complete per-user
	// answer affordable on a request path (see userdata.go). A handler-side
	// re-implementation would either duplicate that scan or reach for a
	// whole-library one.
	ListenedSeconds(userID string) (float64, error)
}

// BookmarkStore is the named-bookmark CRUD slice (pebble_store_bookmarks.go).
//
// itemID here is the CLIENT-VISIBLE libraryItemId (the 36-char sync UUID), not a
// Book ULID: the keyspace was defined that way to mirror real ABS, whose
// create/update/delete surface addresses a bookmark by (item id, time) with the time
// value in the URL path. userdata.go's Bookmarks reader depends on the same choice.
type BookmarkStore interface {
	CreateBookmark(b progress.Bookmark) error
	ListBookmarks(userID, itemID string) ([]progress.Bookmark, error)
	UpdateBookmarkTitle(userID, itemID string, timeSec float64, newTitle string) error
	DeleteBookmark(userID, itemID string, timeSec float64) error
}

// LibraryBookReader reads books and their files.
type LibraryBookReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetBooksByIDs(ids []string) ([]database.Book, error)
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	// GetBookFilesForIDsCore is the batched file read behind the size sort
	// (browse_client_sort.go sizeKeys), which runs over the whole visible library.
	GetBookFilesForIDsCore(bookIDs []string) (map[string][]database.BookFileCore, error)
}

// LibrarySummaryReader reads paged and filtered book summaries.
//
// There is deliberately no unfiltered GetAllBookSummaries here. Its last caller
// was /personalized, which took the first 20 rows of it in storage order (the
// library's OLDEST rows, hidden versions included) and built every home shelf
// from that window, so Recently Added never showed a new book and Continue
// Listening never saw most in-progress ones. It was removed on 2026-10-10 so
// that shape cannot come back: every list on this surface goes through the
// filtered variant with absItemFilterBase.
type LibrarySummaryReader interface {
	// The FILTERED pair is what the ABS item list uses. Using unfiltered reads
	// here is what showed 44,888 items instead of ~16,000.
	GetAllBookSummariesFiltered(limit, offset int, f database.BookSummaryFilter) ([]database.BookSummary, error)
	CountBookSummariesFiltered(f database.BookSummaryFilter) (int, error)
	CountAllBooks() (int, error)
}

// LibrarySearchReader covers search and facets.
//
// There is deliberately no unfiltered SearchBooks and no GetDistinctGenres
// here. Search goes through the filtered variants (see buildSearch), and the
// genre facet through GetGenreCounts, which carries the per-genre numItems a
// /search genre hit needs; both older methods had no caller left on this
// surface when they were removed on 2026-09-28.
type LibrarySearchReader interface {
	// SearchBooksFiltered applies a BookSummaryFilter INSIDE the search scan, so
	// only admitted books count toward limit. The ABS search uses it with
	// absItemFilterBase(); see buildSearch for why SearchBooks alone was wrong.
	SearchBooksFiltered(query string, limit, offset int, f database.BookSummaryFilter) ([]database.Book, error)
	// SearchBookIDsFiltered is SearchBooksFiltered returning IDs only, in the
	// same order; limit 0 means every match. The shared search result cache
	// builds its ranked lists with it (search_book_cache.go).
	SearchBookIDsFiltered(query string, limit, offset int, f database.BookSummaryFilter) ([]string, error)
	// SearchBookRanksFiltered and GetBooksForSearch: see
	// database.SearchResultStore. The result cache patches an entry through
	// point-lookup ranks and hydrates hits skipping unreadable rows singly.
	SearchBookRanksFiltered(query string, ids []string, f database.BookSummaryFilter) (map[string]database.SearchRank, error)
	GetBooksForSearch(ids []string, withSig bool) ([]database.Book, []string, error)
	// GetGenreCounts feeds /filterdata's genre list AND the per-genre numItems
	// that a /search genre hit must carry (AudioBooth decodes search genres as
	// {name, numItems} with both required).
	GetGenreCounts() (map[string]int, error)
	GetDistinctLanguages() ([]string, error)
	// GetDistinctPublishedYears feeds the /filterdata decade facet from the
	// WHOLE library. It replaced a GetAllBooksCore(5000, 0) scan whose first
	// 5,000 ULID-ordered rows were the only ones a decade could ever come from.
	GetDistinctPublishedYears() ([]int, error)
	// GetBooksByTag backs the ?filter=tags.<b64> group (browse_filters.go).
	GetBooksByTag(tag string) ([]string, error)
}

// LibraryCreditReader reads contributors for books.
type LibraryCreditReader interface {
	GetAuthorsByBookIDs(ctx context.Context, bookIDs []string) (map[string][]database.Author, error)
	GetNarratorsByBookIDs(ctx context.Context, bookIDs []string) (map[string][]database.Narrator, error)
	ListNarrators() ([]database.Narrator, error)
}

// LibraryAuthorReader reads authors and their book counts.
type LibraryAuthorReader interface {
	GetAllAuthors() ([]database.Author, error)
	GetAllAuthorBookCounts() (map[int]int, error)
}

// LibrarySeriesReader reads series and their book counts.
type LibrarySeriesReader interface {
	GetSeriesByIDs(ids []int) (map[int]*database.Series, error)
	GetAllSeries() ([]database.Series, error)
	GetAllSeriesBookCounts() (map[int]int, error)
}

// LibraryStore is the read slice of the library the browse + playback surface needs
// (Phase 3 / Phase 5b). Every method already exists on database.Store; declaring the
// narrow interface here keeps store.go untouched and keeps the handler testable
// against a fake rather than a whole PebbleStore.
//
// Note what is NOT here: no writer of any kind. The ABS surface is read + play +
// progress only; management stays on /api/v1 (spec §3.6 router split), and the type
// system is what enforces that rather than a convention nobody rechecks.
//
// Split into the 6 interfaces above on 2026-08-18. This name is retained as
// their composition so the method set is byte-identical and no consumer moves; the
// type checker proves it.
type LibraryStore interface {
	LibraryBookReader
	LibrarySummaryReader
	LibrarySearchReader
	LibraryCreditReader
	LibraryAuthorReader
	LibrarySeriesReader
}

// IdentityStore is the sync_item + sync_file keyspace slice.
//
// 🔴 EVERY client-visible id on this surface comes from here and NOWHERE else.
// libraryItemId must be the 36-char sync_item UUID because Absorb splits compound
// ids by FIXED BYTE OFFSET substring(0,36) at 4+ call sites (§1.7.1) — our 26-char
// Book ULIDs would mis-truncate into the wrong /api/me/progress path. `ino` must be
// the sync_file id and never a real filesystem inode, because this app moves and
// reorganizes files as its core function and an inode does not survive a move across
// filesystems or a copy-then-replace (§4.2b) — that would break every offline
// client's cached download URL.
type IdentityStore interface {
	MintOrGetSyncID(bookID string) (string, error)
	ResolveSyncItem(syncID string) (*database.SyncItem, error)
	MintOrGetSyncFileID(bookID, fileID string) (string, error)
	// MintOrGetSyncFileIDs resolves a whole book's files in one lock acquisition
	// and one fsync. The mapper uses this; calling the singular form per file is
	// what made broad searches take tens of seconds.
	MintOrGetSyncFileIDs(bookID string, fileIDs []string) (map[string]string, error)
	GetSyncFileID(bookID, fileID string) (string, bool, error)
	// GetSyncIDForBook is the read-only reverse lookup (no mint, no write),
	// used on render/retry paths that must not write (canonicalBookID).
	GetSyncIDForBook(bookID string) (string, bool, error)
	ListSyncFilesForBook(bookID string) ([]database.SyncFile, error)
	// ListSyncAliases names the merge losers' syncIDs that still resolve to a
	// live syncID. The bookmark routes read and match bookmarks stored under
	// them (bookmarks.go), because a merge does not move bookmarks.
	ListSyncAliases(syncID string) ([]string, error)
}

// AliasUseRecorder records that a user's client addressed a merge loser's
// libraryItemId (database.SyncAliasUseStore). See item_ref.go.
type AliasUseRecorder interface {
	RecordSyncAliasUse(userID, aliasSyncID string) error
}

// ChapterStore reads the persisted per-book chapter timeline (Phase 4). Optional:
// with no chapter store the mapper synthesizes one chapter per track, which is what
// real ABS does for a multi-file book anyway.
type ChapterStore interface {
	GetChaptersForBook(bookID string) ([]database.Chapter, error)
}

// ProgressStore is the existing per-user listening-progress subsystem (spec §1: we
// adapt it, we do not rebuild it).
//
// The play + session-sync paths need it for one requirement in particular:
// PlaySession.currentTime must be the user's TRUE latest position. AudioBooth takes
// max() on position at session start while IGNORING timestamps
// (SessionManager.swift:175-180), so a 0 or a session-start snapshot here silently
// rewinds the user (§1.8.7). Optional — with no store, sessions still play, they
// just start at 0 and remember nothing.
type ProgressStore interface {
	GetUserPosition(userID, bookID string) (*database.UserPosition, error)
	SetUserPosition(userID, bookID, segmentID string, positionSeconds float64) error
	GetUserBookState(userID, bookID string) (*database.UserBookState, error)
	SetUserBookState(state *database.UserBookState) error
	// ClearUserPositions backs DELETE /api/me/progress/:id ("reset progress"). It
	// clears EVERY segment row for the (user, book), not just the ABS whole-book
	// one: the user asked to start the book over, and leaving the app's own
	// per-chapter positions behind would resurrect the old place the next time the
	// in-app reader touched the book.
	ClearUserPositions(userID, bookID string) error
}

// Options are the handler's dependencies.
type Options struct {
	Config   *absauth.Config
	Store    Store
	Resolver *servermiddleware.ABSIdentityResolver
	// UserData is optional in Phase 1 (no ABS progress records exist yet) and is
	// wired by Phase 6. When nil the handler serves empty arrays and logs a warning
	// once at construction, because an empty list is only safe while it is genuinely
	// the complete list.
	UserData UserDataProvider

	// Library and Identity together gate the browse + playback surface: with either
	// nil, Register skips those routes entirely rather than registering handlers that
	// would answer with a half-built body. wireABSRoutes refuses to boot when the
	// configured store cannot supply them, so a real server can never degrade
	// silently into the auth-only surface.
	Library  LibraryStore
	Identity IdentityStore
	Chapters ChapterStore
	Progress ProgressStore
	// AliasUses records which alias item ids each user's client has addressed
	// (item_ref.go noteAliasUse). Nil records nothing: /api/me then carries no
	// alias rows for aliases first used from now on.
	AliasUses AliasUseRecorder
	// Bookmarks gates the bookmark CRUD routes. Nil means they are not registered
	// at all rather than registered and answering 500 — a client that gets a 404
	// hides the feature, while one that gets a 500 shows an error on every open.
	Bookmarks BookmarkStore
	// Playlists is optional: nil keeps the playlist route answering the empty page
	// it answered before, which is a valid Page<T>, rather than 500-ing.
	Playlists PlaylistStore
	// Collections is optional on the same terms as Playlists: nil keeps the list
	// route answering the empty page, and the write routes report the feature as
	// unavailable rather than 500-ing. Unlike playlists these are server-wide —
	// see collections.go.
	Collections CollectionStore
	// CollectionViewerMembers evaluates dynamic collections that use a per-user
	// rule for the signed-in user. Nil means they show no books (fail closed),
	// never the creator's stored list; see collections.go.
	CollectionViewerMembers CollectionViewerMembers

	// SearchResults is the shared search result cache. When set, /search book
	// hits come from it and the /search document cache is invalidated by the
	// store change generation instead of only by its TTL. nil keeps the
	// direct search.
	SearchResults *searchcache.Cache
	// Prefs reads each user's explicit-content opt-in (audience.ShowsExplicit).
	// Nil reads every user as not opted in: the narrow default.
	Prefs audience.PrefReader

	// CoverRoot is config.AppConfig.RootDir — the library root that
	// metadata.CoverPathForBook resolves covers under, and the base for the relative
	// paths reported on library items.
	CoverRoot string
	// LibraryName is the display name of the single library we expose. Empty means
	// "Books".
	LibraryName string
	// PublicOrigin, when non-nil, returns the configured public URL that SSO's
	// browser hop is built on (openid.go oidcOrigin). It is called per request,
	// not once here, because the server's ExternalURL is set after routes are
	// wired. Nil, empty or unusable means "use the request's Host".
	PublicOrigin func() string
	// ThrottleKey returns the bucket the POST /login and POST /auth/refresh failure
	// throttle charges a request to. wireABSRoutes passes loginThrottleKey, which
	// keys a tunnel visitor on its own address (CF-Connecting-IP, believed only from
	// a configured tunnel connector) instead of the connector's, so one visitor
	// cannot spend the budget every other visitor through that connector shares.
	// Nil, or an empty answer, keys on c.ClientIP() as before. It decides only the
	// throttle bucket: audit events and sessions still record c.ClientIP().
	ThrottleKey func(*gin.Context) string
	// IdentityThrottleKey is ThrottleKey's replacement on a server that runs
	// under core identity (F4-08 B10b1): the bucket for the failure throttle
	// (POST /login, POST /auth/refresh) and for hop 1's per-credential rate
	// limiter. The gin binder that ThrottleKey's loginThrottleKey reads (its
	// CFAccessVerified marker) does not run there, so the wiring builds this
	// from cfaccess.ClientAddrTrust.ClientBucket and core's stage 0 address
	// (httpapi.ClientAddrFrom). It is read only on a request bound to a
	// legacyauth.Identity; an unbound request keeps ThrottleKey, so the gin copy
	// stays authoritative until it is deleted (B10h). Nil, or an empty answer,
	// falls back to ThrottleKey and then to c.ClientIP(), never to no bucket.
	IdentityThrottleKey func(*http.Request) string
	// Throttle is the failed-login throttle. The server passes the one it also
	// gives the web login, so both share their per-account and per-source
	// counters. Nil builds a private one.
	Throttle *coreauth.Throttle
}

// itemsCountEntry is one cached filtered count and when it was computed.
type itemsCountEntry struct {
	count int
	at    time.Time
}

// Handler serves the ABS auth surface.
type Handler struct {
	cfg      *absauth.Config
	store    Store
	resolver *servermiddleware.ABSIdentityResolver
	userData UserDataProvider
	throttle *coreauth.Throttle
	// throttleKeyFn is Options.ThrottleKey; read through throttleKey.
	throttleKeyFn func(*gin.Context) string
	// identityThrottleKeyFn is Options.IdentityThrottleKey; read through
	// clientBucket.
	identityThrottleKeyFn func(*http.Request) string

	library     LibraryStore
	identity    IdentityStore
	chapters    ChapterStore
	progress    ProgressStore
	bookmarks   BookmarkStore
	playlists   PlaylistStore
	collections CollectionStore
	// collectionViewerMembers: see Options.CollectionViewerMembers.
	collectionViewerMembers CollectionViewerMembers
	coverRoot               string
	libraryName             string

	// aliasUses records alias item-id uses; aliasUseSeen remembers the ones
	// already recorded by this process (userID + "\x00" + alias). See
	// item_ref.go noteAliasUse.
	aliasUses    AliasUseRecorder
	aliasUseSeen sync.Map

	// sessions holds the live play sessions. See play.go: they are in-memory on
	// purpose, and a sync for an id we do not know is answered idempotently rather
	// than 404'd, because AudioBooth cannot detect an expired session (it rewraps
	// errors and loses the status code) and so will never re-create one (§1.8.8 #8).
	sessions *sessionRegistry

	// oidcRequests parks /auth/openid (hop 1) requests until the system browser
	// arrives at /auth/openid/browser (hop 2). Bounded per credential and
	// globally, single-use; see openid.go oidcTTLStore. Per handler, and timed
	// by h.now, so SetClock drives expiry.
	oidcRequests *oidcTTLStore[oidcPendingRequest]
	// Hop-1 rate limiters per verified credential (openid.go oidcRateKey):
	// one for shared group service tokens, one for individual people. Never
	// Start()ed, so no idle sweep runs: the keys are verified credentials times
	// the proxy address — a handful — and the limiter's least-recently-seen cap
	// bounds them anyway, so a sweeper goroutine would need a lifecycle for
	// nothing.
	oidcSharedLimiter *servermiddleware.IPRateLimiter
	oidcPersonLimiter *servermiddleware.IPRateLimiter
	// oidcConsentKey keys the consent form's CSRF token (openid.go
	// oidcConsentToken). Random per process: the parked requests it protects
	// do not survive a restart either.
	oidcConsentKey []byte
	// oidcPublicOrigin is Options.PublicOrigin (may be nil).
	oidcPublicOrigin func() string

	// refreshLocks holds one mutex per session id — the per-session single-flight
	// lock of §3.4 step 1. It serializes concurrent refreshes of the SAME session so
	// two simultaneous requests cannot rotate twice and orphan each other, while
	// refreshes of different sessions stay fully parallel.
	//
	// It is only ever keyed by a session id that already resolved from a real refresh
	// token or a real CF identity, so its size is bounded by the number of genuine
	// devices — an attacker replaying random tokens cannot make it grow.
	refreshLocks sync.Map // sessionID -> *sync.Mutex

	// itemsCount caches the filtered library-item count per filter identity.
	// CountBookSummariesFiltered is a full-library scan, and this endpoint is polled
	// on every library page, so an uncached count made latency a flat ~2s regardless
	// of which page was requested. See countItems in browse.go.
	itemsCountMu sync.Mutex
	itemsCount   map[string]itemsCountEntry

	// authorsCache holds the fully-built contributor index: the author and narrator
	// lists AND the book ids behind each entry. The client requests up to 93
	// consecutive pages of the author list (jump-to-letter), and building it walks
	// the whole library — see authorDTOsCached in browse.go.
	//
	// 🔴 ONE POINTER, NOT PARALLEL SLICES. The lists and the id maps are published
	// together or not at all, so a drill-down can never be answered from a different
	// build than the tile whose count the user just read.
	authorsCacheMu sync.Mutex
	authorsCache   perAudience[*contributorIndex]
	authorsCacheAt perAudience[time.Time]

	// 🔴 THE TTL ALONE IS NOT ENOUGH — it bounds how OFTEN the index is rebuilt,
	// not how MANY rebuilds run at once. contributorsCached deliberately builds
	// outside authorsCacheMu (see its comment), so without this every request
	// that arrives while the cache is cold starts its own full-library scan.
	//
	// 🔴 THIS HERD WAS ALREADY LIVE — it is NOT a hazard /filterdata introduced.
	// An earlier version of this comment claimed /authors was the only trigger
	// and that it needed a deliberate tap on the Authors tab. Both halves were
	// false. Before /filterdata was moved onto the index there were already
	// EIGHT call sites in browse.go, including Personalized (the ABS home
	// shelves), LibrarySearch (typeahead-shaped) and filteredItems
	// (?filter=authors.*|narrators.*) — none of them a deliberate tab tap.
	//
	// /filterdata makes one more, so the fix is more warranted than that story
	// claimed, not less. State it correctly: the herd is pre-existing, and this
	// change would have made a bad situation worse rather than creating it.
	//
	// The group coalesces concurrent cold callers onto ONE build; the winner's
	// result is shared with every waiter.
	authorsCacheSF singleflight.Group

	// seriesBooksCache maps series id → the visible books in that series.
	//
	// Built by ONE pass over the visible set rather than one lookup per series.
	// GetBooksBySeriesIDCore exists and would be the obvious call, but the
	// library has 14,625 series and pebble_store.go:70 records that this getter
	// falls back to a FULL PEBBLE SCAN when memdb is cold — 14,625 full scans
	// would freeze the library, not merely slow the endpoint. Same reasoning,
	// and the same shape, as the author cache above.
	seriesBooksCacheMu sync.Mutex
	seriesBooksCache   perAudience[map[int]seriesBooksBuilt]
	seriesBooksCacheAt perAudience[time.Time]
	// seriesBooksSF coalesces concurrent rebuilds (a request that found no
	// grouping, or the background refresh behind an expired one) onto one pass.
	seriesBooksSF singleflight.Group

	// attrIndex caches the visible-book attribute projection behind the
	// genre/language/publisher/decade/tag/progress filters (browse_filters.go),
	// so a filter request — and every page of one — reads memory instead of
	// walking the whole library. Same TTL + single-flight shape as the series
	// grouping above.
	attrIndexMu sync.Mutex
	attrIndex   perAudience[*visibleAttrIndex]
	attrIndexAt perAudience[time.Time]
	// attrIndexGen is the library generation the index was built at.
	attrIndexGen perAudience[uint64]
	attrIndexSF  singleflight.Group

	// One background refresher per cache: an expired build is served while its
	// refresher rebuilds it (cache_refresh.go).
	//
	// Every library-wide cache here is keyed by audience.Audience: the owner,
	// a user allowed explicit content, everyone else, and each user the owner
	// shared books with see different books (internal/audience), so each
	// builds its own view. Users without shares share the three class views,
	// so the caches stay bounded by 3 + the users with shares.
	contributorsRefresh audienceRefreshers
	filterDataRefresh   audienceRefreshers
	seriesBooksRefresh  audienceRefreshers

	// filterDataCache holds the whole /filterdata document.
	//
	// 🔴 IT WAS UNCACHED AND IT IS NOT CHEAP. Measured against production
	// (68K rows) on 2026-08-25: 7.17s and 6.57s on two CONSECUTIVE calls — the
	// second no faster than the first, which is what "no cache at all" looks
	// like from outside. GetDistinctGenres (now GetGenreCounts) and
	// GetDistinctLanguages each walk the entire book:* keyspace and
	// json.Unmarshal every row to read ONE field, and publishedDecades (then a 5000-row GetAllBooksCore projection,
	// since 2026-09-11 a whole-library GetDistinctPublishedYears walk) is a
	// third pass, so the endpoint pays three library scans per request on the
	// page-load path.
	//
	// Cached as ONE document for the same reason authorsCache is one pointer:
	// the eight lists are published together or not at all. Readers only ever
	// serialize it, never mutate it.
	filterDataMu       sync.Mutex
	filterDataCache    perAudience[*filterDataResponse]
	filterDataCachedAt perAudience[time.Time]
	filterDataSF       singleflight.Group

	// searchCache holds finished /search documents per (library, query).
	//
	// Measured on production 2026-09-05: 7.6–8.7s per search, and the phone
	// re-issues the same query as the user backs out and taps again. The
	// user asked for a repeat within a couple of minutes to be answered from
	// the previous result; see absSearchCacheTTL. Bounded (absSearchCacheMax)
	// because the key is user input. Single-flighted for the same reason the
	// other caches are: the TTL bounds how often a query is recomputed, not
	// how many identical computations run at once.
	searchCacheMu sync.Mutex
	searchCache   map[string]searchCacheEntry
	searchSF      singleflight.Group
	// prefs is Options.Prefs.
	prefs audience.PrefReader
	// bookSearch is Options.SearchResults.
	bookSearch *searchcache.Cache

	// now and newID are injectable for deterministic tests.
	now   func() time.Time
	newID func() string
}

// New validates dependencies and constructs the handler. It refuses to build when the
// ABS API is disabled, so a misconfigured server registers nothing rather than
// serving a half-wired surface.
func New(o Options) (*Handler, error) {
	if o.Config == nil {
		return nil, errors.New("abs: config is required")
	}
	if !o.Config.Enabled {
		return nil, errors.New("abs: refusing to build handler for a disabled ABS API")
	}
	if o.Store == nil {
		return nil, errors.New("abs: store is required")
	}
	// A nil resolver would leave the surface authenticating nothing while /login still
	// worked — closed, but confusingly broken. Refuse to build instead.
	if o.Resolver == nil {
		return nil, errors.New("abs: identity resolver is required")
	}
	name := strings.TrimSpace(o.LibraryName)
	if name == "" {
		name = "Books"
	}
	throttle := o.Throttle
	if throttle == nil {
		throttle = coreauth.NewThrottle(coreauth.ThrottleLimits{}, nil, nil)
	}
	h := &Handler{
		cfg:                     o.Config,
		store:                   o.Store,
		resolver:                o.Resolver,
		userData:                o.UserData,
		throttle:                throttle,
		throttleKeyFn:           o.ThrottleKey,
		identityThrottleKeyFn:   o.IdentityThrottleKey,
		library:                 o.Library,
		identity:                o.Identity,
		chapters:                o.Chapters,
		playlists:               o.Playlists,
		collections:             o.Collections,
		collectionViewerMembers: o.CollectionViewerMembers,
		bookSearch:              o.SearchResults,
		prefs:                   o.Prefs,
		progress:                o.Progress,
		bookmarks:               o.Bookmarks,
		aliasUses:               o.AliasUses,
		coverRoot:               o.CoverRoot,
		libraryName:             name,
		itemsCount:              map[string]itemsCountEntry{},
		now:                     time.Now,
		newID:                   func() string { return ulid.Make().String() },
	}
	h.sessions = newSessionRegistry(h.nowFn)
	// The resolver judges bearer requests on the handler's clock, so a session
	// that refresh slides and the token that bearer use verifies share one
	// timeline (both time.Now in production; SetClock moves both in tests).
	o.Resolver.UseClock(h.nowFn)
	h.oidcRequests = newOIDCTTLStore[oidcPendingRequest](oidcStoreCap)
	h.oidcSharedLimiter = servermiddleware.NewIPRateLimiter(oidcSharedRatePerMinute, oidcSharedRateBurst)
	h.oidcPersonLimiter = servermiddleware.NewIPRateLimiter(oidcPersonRatePerMinute, oidcPersonRateBurst)
	h.oidcPublicOrigin = o.PublicOrigin
	h.oidcConsentKey = make([]byte, 32)
	if _, err := rand.Read(h.oidcConsentKey); err != nil {
		return nil, fmt.Errorf("abs: generate openid consent key: %w", err)
	}
	return h, nil
}

// nowFn indirects through the handler so SetClock also moves session expiry.
func (h *Handler) nowFn() time.Time { return h.now() }

// HasBrowseSurface reports whether the Phase 3 / Phase 5b routes were registered.
func (h *Handler) HasBrowseSurface() bool { return h.library != nil && h.identity != nil }

// SetSleep replaces the throttle's delay function. Tests inject a no-op.
func (h *Handler) SetSleep(fn func(time.Duration)) { h.throttle.SetSleep(fn) }

// SetClock replaces the handler clock. Tests use it to cross a grace boundary. The
// identity resolver follows it too (New binds the resolver to nowFn), so
// access-token expiry, session liveness and sliding extension all run on the
// same timeline as refresh.
func (h *Handler) SetClock(fn func() time.Time) {
	if fn != nil {
		h.now = fn
		h.throttle.SetClock(fn)
	}
}

// HasUserDataProvider reports whether Phase 6's progress/bookmark provider is wired.
func (h *Handler) HasUserDataProvider() bool { return h.userData != nil }

// Register registers every ABS route on the given router.
//
// Each route is registered EXPLICITLY and individually. That is not stylistic: the
// SPA NoRoute catch-all would otherwise answer any unregistered ABS path with a 200
// and index.html, and §1.8.6 / §1.7.3 item 11 make a 200-with-HTML fatal to both
// clients (the status guard passes, then the JSON cast fails).
//
// /ping and /status are intentionally unauthenticated at the app layer: §1.7.3 item
// 14 — /ping gates Absorb's whole online/offline state machine, and AudioBooth probes
// /status before it has anything to authenticate with. They remain
// Cloudflare-Access-authenticated at the edge (§1.9.3), so this is not a public
// surface.
func (h *Handler) Register(r gin.IRouter) {
	r.GET("/ping", h.Ping)
	r.GET("/status", h.Status)

	r.POST("/login", h.Login)
	r.POST("/auth/refresh", h.Refresh)

	// Single sign-on, three hops (see openid.go). All are unauthenticated at the
	// app layer by necessity, and none of them completes without a verified
	// person:
	//   - /auth/openid is called by the app's own HTTP client with only a
	//     service token. It resolves nobody; it parks the request and 302s to
	//     the browser hop on this origin.
	//   - GET /auth/openid/browser runs in the system browser, where Cloudflare
	//     Access authenticates the PERSON, and renders a consent page. It mints
	//     nothing.
	//   - POST /auth/openid/browser is that page's Allow/Deny. It mints a code
	//     only for a verified person presenting the CSRF token bound to the
	//     request id and that person.
	//   - /auth/openid/callback is authenticated by the one-time code plus its
	//     PKCE verifier.
	r.GET("/auth/openid", h.OpenIDAuthorize)
	r.GET(OIDCBrowserPath, h.OpenIDBrowser)
	r.POST(OIDCBrowserPath, h.OpenIDBrowserConsent)
	r.GET("/auth/openid/callback", h.OpenIDCallback)

	auth := servermiddleware.ABSRequireAuth(h.resolver)
	r.POST("/logout", auth, h.Logout)
	// Re-validates an existing credential and re-reports the user. Carries the same
	// §1.8.1 complete-mediaProgress obligation as /api/me — see authorize.go. Must
	// also appear in absReservedPaths, or gin 301s it into the app API.
	r.POST("/api/authorize", auth, h.Authorize)
	r.GET("/api/me", auth, h.Me)
	r.GET("/api/me/sessions", auth, h.Sessions)
	r.DELETE("/api/me/sessions/:id", auth, h.DeleteSession)

	if !h.HasBrowseSurface() {
		return
	}

	// ── Phase 3: library browse ─────────────────────────────────────────────
	r.GET("/api/libraries", auth, h.Libraries)
	r.GET("/api/libraries/:libraryId", auth, h.Library)
	r.GET("/api/libraries/:libraryId/items", auth, h.LibraryItems)
	r.GET("/api/libraries/:libraryId/personalized", auth, h.Personalized)
	r.GET("/api/libraries/:libraryId/series", auth, h.LibrarySeries)
	r.GET("/api/libraries/:libraryId/collections", auth, h.LibraryCollections)
	r.GET("/api/libraries/:libraryId/playlists", auth, h.LibraryPlaylists)
	// Collection CRUD. POST /api/collections is the route the app called and got
	// a 404 from on 2026-08-16 — five times in two seconds, which is what a user
	// pressing Create repeatedly looks like in the journal.
	//
	// No collision-table entry is needed: "/api/collections" is already in
	// absUnimplementedNamespaces, so absReservedPath() matches it and these paths
	// never enter the /api/* → /api/v1/* redirect. That reservation matters more
	// here than it did for playlists — a 301 on a POST drops the body on many
	// clients, so an unreserved create route would "succeed" with an empty
	// payload. Writes are gated on PermCollectionsManage inside each handler.
	r.GET("/api/collections/:id", auth, h.CollectionDetail)
	r.POST("/api/collections", auth, h.CreateCollection)
	r.PATCH("/api/collections/:id", auth, h.UpdateCollection)
	r.DELETE("/api/collections/:id", auth, h.DeleteCollection)
	r.POST("/api/collections/:id/book", auth, h.AddBookToCollection)
	r.DELETE("/api/collections/:id/book/:bookId", auth, h.RemoveBookFromCollection)
	// Batch membership edits (AudioBooth's multi-select "add to collection").
	// Both 301'd into /api/v1 on prod until 2026-09-19 — the client re-issued the
	// POST as a GET and nothing was added. Wildcard name MUST stay ":id": gin
	// panics at startup on two names for one path position.
	r.POST("/api/collections/:id/batch/add", auth, h.BatchAddToCollection)
	r.POST("/api/collections/:id/batch/remove", auth, h.BatchRemoveFromCollection)
	// The DETAIL route the app calls when a playlist is opened. Without it the
	// path 301'd into /api/v1/playlists/:id and every playlist rendered empty.
	// Reserved from the redirect by the "/api/playlists/" prefix — see
	// absReservedPathPrefixes, where the trailing slash is load-bearing.
	r.GET("/api/playlists/:id", auth, h.PlaylistDetail)
	// Playlist mutations (playlists_write.go). Every one 301'd into /api/v1 and
	// was downgraded to a GET by the client until 2026-09-19. Each is claimed
	// individually in absCollisionDetailRoutes; see that list for why the two
	// shapes the app API also serves (POST bare, DELETE :id) belong to ABS while
	// the ABS surface is on.
	r.POST("/api/playlists", auth, h.CreatePlaylist)
	r.PATCH("/api/playlists/:id", auth, h.UpdatePlaylist)
	r.DELETE("/api/playlists/:id", auth, h.DeletePlaylist)
	r.POST("/api/playlists/:id/batch/add", auth, h.BatchAddToPlaylist)
	r.POST("/api/playlists/:id/batch/remove", auth, h.BatchRemoveFromPlaylist)
	r.DELETE("/api/playlists/:id/item/:libraryItemId", auth, h.RemovePlaylistItem)
	r.GET("/api/libraries/:libraryId/authors", auth, h.LibraryAuthors)
	// The item surface emits these ids in media.metadata.authors. The ABS client
	// follows them when a user taps an author in a book detail screen, so this
	// must be an explicit ABS route rather than falling through to /api/v1.
	r.GET("/api/authors/:id", auth, h.AuthorDetail)
	// Author portraits (Lissen passes ?width=). No author image exists in our data
	// model, so an honest 404 — see AuthorImage. Claimed from the redirect in
	// absCollisionDetailRoutes: /api/authors has a live /api/v1 twin.
	r.GET("/api/authors/:id/image", auth, h.AuthorImage)
	r.HEAD("/api/authors/:id/image", auth, h.AuthorImage)
	r.GET("/api/series/:id", auth, h.SeriesDetail)
	r.GET("/api/libraries/:libraryId/narrators", auth, h.LibraryNarrators)
	// Narrator portraits. There is no narrator image anywhere in our data model
	// (database.Narrator is id+name), so this is an honest 404 — registered so the
	// request stops 301ing into /api/v1/narrators/:id/image and 404ing there.
	r.GET("/api/narrators/:id/image", auth, h.NarratorImage)
	r.HEAD("/api/narrators/:id/image", auth, h.NarratorImage)
	// Send-to-e-reader. No outbound email exists on this server, so this answers
	// a clear 400 instead of the 301 → GET downgrade the app used to get.
	r.POST("/api/emails/send-ebook-to-device", auth, h.SendEbookToDevice)
	r.GET("/api/libraries/:libraryId/filterdata", auth, h.LibraryFilterData)
	// Lissen's Genre grouping reads genresWithCount from here.
	r.GET("/api/libraries/:libraryId/stats", auth, h.LibraryStats)
	r.GET("/api/libraries/:libraryId/search", auth, h.LibrarySearch)
	// Podcast stub: a probing client gets a valid empty response, not an error
	// (§1.8.6 — the wrapper key is required, and `{}` throws).
	r.GET("/api/libraries/:libraryId/recent-episodes", auth, h.RecentEpisodes)

	r.GET("/api/items/:id", auth, h.Item)
	// Lissen resolves a search hit's series books in one call. Static "batch"
	// beside the ":id" wildcard is fine for gin; only POST uses this shape.
	r.POST("/api/items/batch/get", auth, h.ItemsBatchGet)
	// The cover endpoint is deliberately OUTSIDE the auth middleware. §1.8.8 item 7 /
	// §1.9.5: AudioBooth's widget extension sends no headers at all — not even
	// ?token= — and its widget cover art has no other path. It stays
	// Cloudflare-Access-gated at the edge in Modes B/C, and the residual exposure
	// (cover images fetchable by anyone who knows a 36-char item UUID; no metadata,
	// no audio, no progress) is the owner-accepted, documented tradeoff.
	r.GET("/api/items/:id/cover", h.ItemCover)
	r.HEAD("/api/items/:id/cover", h.ItemCover)

	// ── Phase 5b: playback ──────────────────────────────────────────────────
	r.POST("/api/items/:id/play", auth, h.Play)
	r.GET("/api/items/:id/file/:ino", auth, h.ItemFile)
	r.GET("/api/items/:id/file/:ino/download", auth, h.ItemFileDownload)

	// HEAD on the byte-serving routes.
	//
	// gin registers one method per call, so a GET-only route answers HEAD with
	// 404 — not 405 — which is indistinguishable from "this file does not
	// exist". That cost a real measurement: a probe built to find book_file rows
	// with no bytes behind them reported 100% of 1,786 files missing, and passed
	// its own sanity check, because a fabricated ino returned the same 404 as
	// every real one. A uniformly-dead instrument agrees with any hypothesis.
	//
	// Verified against production before this change, on the SAME url:
	//   GET  /api/items/<real>  -> 200
	//   HEAD /api/items/<real>  -> 404
	// and after, the pair must differ only in the presence of a body.
	//
	// No handler change is needed. Every one of these ends in
	// httputil.ServeFileWithRange -> http.ServeContent, which already omits the
	// body for HEAD while still writing Content-Length, Content-Type, ETag and
	// Accept-Ranges. ABSRequireAuth likewise already accepts ?token= on
	// MethodHead (middleware/absauth.go:578,603) — the routing table was the
	// only thing missing.
	r.HEAD("/api/items/:id/file/:ino", auth, h.ItemFile)
	r.HEAD("/api/items/:id/file/:ino/download", auth, h.ItemFileDownload)
	r.POST("/api/session/:id/sync", auth, h.SessionSync)
	r.POST("/api/session/:id/close", auth, h.SessionClose)
	// Offline upload, single-session half. Registered purely so it cannot 404:
	// ShelfPlayer sends it after every play/pause with maxAttempts:1 and treats a
	// 404 as "connection offline" (§1.8.8 item 1). Static segment deliberately
	// sits alongside the ":id" sibling above — gin prefers the literal match.
	r.POST("/api/session/local", auth, h.SessionLocal)
	// Offline upload, bulk half: the app's queued offline listening. Applies each
	// session's position through the offline-replay merge (session_local_all.go).
	r.POST("/api/session/local-all", auth, h.SessionLocalAll)

	// UNAUTHENTICATED by protocol requirement (§1.8.3). AudioBooth has no
	// contentUrl field at all (zero repo-wide hits) and streams exclusively from
	// this path; the session id is the capability. It is a freshly minted 36-char
	// UUID, unguessable and scoped to one book for one user, and it stops working
	// when the session expires.
	r.GET("/public/session/:id/track/:index", h.PublicSessionTrack)

	// ── Phase 6: progress mutation ──────────────────────────────────────────
	//
	// Registered after the browse block because every one of them resolves a
	// client-visible libraryItemId through h.identity.
	//
	// gin routes the static "batch" sibling alongside the ":id" wildcard at the
	// same depth correctly on v1.12.0 (verified: no panic, no mis-dispatch), so
	// batch is a real route rather than a branch inside the :id handler.
	r.GET("/api/me/progress", auth, h.MediaProgressList)
	r.GET("/api/me/progress/:id", auth, h.MediaProgressGet)
	r.PATCH("/api/me/progress/:id", auth, h.MediaProgressPatch)
	r.PATCH("/api/me/progress/batch/update", auth, h.MediaProgressBatchUpdate)
	r.DELETE("/api/me/progress/:id", auth, h.MediaProgressDelete)
	// ── remove from Continue Listening ──────────────────────────────────────
	//
	// 🔴 THE PATH AND THE METHOD ARE BOTH NON-OBVIOUS. Read before "tidying".
	//
	// Verified against AudioBooth's own source (SessionService.swift:181-193,
	// MPL-2.0), which is the authority here — the oracle has no such route at all
	// and this spec's §1.8.6 recorded the wrong shape:
	//
	//	NetworkRequest(path: "/api/me/progress/\(progressID)/remove-from-continue-listening",
	//	               method: .get)
	//
	// So it is a **GET**, not a POST, and it hangs off **/api/me/progress/:id**,
	// not /api/me/item/:id. We shipped only the POST-on-/api/me/item form, so every
	// tap 404'd before reaching a handler — which is exactly why the owner reported
	// this as still broken after the Phase 6 write half shipped.
	//
	// :id is the mediaProgress ROW id; lookupItemRef (item_ref.go) accepts that and the bare
	// libraryItemId. The response must be a NON-EMPTY JSON object: the client
	// decodes into an empty `struct Response: Codable {}` and NetworkService treats
	// an empty body as a decoding error (§1.8.6).
	r.GET("/api/me/progress/:id/remove-from-continue-listening", auth, h.RemoveFromContinueListening)
	// Tolerated aliases. Cheap, and each is a shape some ABS client or a future
	// AudioBooth version could plausibly use; a 404 here is user-visible breakage
	// while an extra route costs nothing.
	r.POST("/api/me/progress/:id/remove-from-continue-listening", auth, h.RemoveFromContinueListening)
	r.POST("/api/me/item/:id/remove-from-continue-listening", auth, h.RemoveFromContinueListening)
	r.GET("/api/me/item/:id/remove-from-continue-listening", auth, h.RemoveFromContinueListening)

	// ── Phase 6: listening statistics ───────────────────────────────────────
	//
	// 200 rather than 404 — NOT cosmetic. AudioBooth's NetworkService flips the
	// server's connection indicator to `.connectionError` (the orange dot) on ANY
	// non-2xx, and /api/me/listening-stats is fetched on every home-screen refresh.
	// See stats.go for why §1.8.6's "prefer 404" guidance was wrong.
	r.GET("/api/me/listening-stats", auth, h.ListeningStats)
	r.GET("/api/me/listening-sessions", auth, h.ListeningSessions)
	r.GET("/api/me/stats/year/:year", auth, h.YearStats)
	// Registered BEFORE the bookmark block so it is not gated on a bookmark store,
	// and note the literal "listening-sessions" sits where /api/me/item/:id would —
	// gin routes the static sibling ahead of the wildcard, which the tests pin.
	r.GET("/api/me/item/listening-sessions/:id", auth, h.ItemListeningSessions)

	if h.bookmarks == nil {
		return
	}
	// ── Phase 6: bookmarks CRUD ─────────────────────────────────────────────
	r.GET("/api/me/bookmarks/:id", auth, h.ListItemBookmarks)
	r.POST("/api/me/item/:id/bookmark", auth, h.CreateBookmark)
	r.PATCH("/api/me/item/:id/bookmark", auth, h.UpdateBookmark)
	// The TIME VALUE is the path parameter — real ABS keys a bookmark by
	// (libraryItemId, time), not by an opaque bookmark id.
	r.DELETE("/api/me/item/:id/bookmark/:time", auth, h.DeleteBookmark)
}

// HasBookmarkSurface reports whether the Phase 6 bookmark CRUD routes were
// registered.
func (h *Handler) HasBookmarkSurface() bool { return h.bookmarks != nil }

// ── shared helpers ──────────────────────────────────────────────────────────

// lockForSession returns the per-session single-flight mutex, creating it on demand.
func (h *Handler) lockForSession(sessionID string) *sync.Mutex {
	v, _ := h.refreshLocks.LoadOrStore(sessionID, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// isActiveUser treats an empty status as active, matching RequireAuth's behaviour on
// /api/v1 for rows written before the column existed.
func isActiveUser(u *database.User) bool {
	if u == nil {
		return false
	}
	s := strings.ToLower(strings.TrimSpace(u.Status))
	return s == "" || s == "active"
}

// userPayload loads the user's complete progress and bookmark lists.
//
// A provider error is propagated so the caller can answer 5xx. That is deliberate:
// serving a 200 with an empty mediaProgress when we simply could not read it would
// make AudioBooth delete every local progress row (§1.8.1). A 5xx just makes the
// client retry.
func (h *Handler) userPayload(userID string) (progress, bookmarks []any, err error) {
	if h.userData == nil {
		// Phase 1 has no ABS progress records at all, so the empty list IS the
		// complete list. Phase 6 wires a real provider.
		return []any{}, []any{}, nil
	}
	progress, err = h.userData.ClientMediaProgress(userID)
	if err != nil {
		return nil, nil, err
	}
	bookmarks, err = h.userData.Bookmarks(userID)
	if err != nil {
		return nil, nil, err
	}
	if progress == nil {
		progress = []any{}
	}
	if bookmarks == nil {
		bookmarks = []any{}
	}
	return progress, bookmarks, nil
}

// buildAuthResponse renders the shared /login and /auth/refresh body.
func (h *Handler) buildAuthResponse(user *database.User, accessToken, refreshToken string, progress, bookmarks []any) authResponse {
	return authResponse{
		Source:         "audiobook-organizer",
		EreaderDevices: []ereaderDevice{},
		ServerSettings: h.buildServerSettings(),
		User:           h.buildUser(user, accessToken, refreshToken, progress, bookmarks),
		// §1.8.2 LOGIN BLOCKER: never null. Load() guarantees a 36-char UUID.
		UserDefaultLibraryID: h.cfg.DefaultLibraryID,
	}
}

// respondJSON writes a JSON body. It exists so no ABS handler can accidentally return
// an empty 200, which is fatal for any typed endpoint (§1.8.6).
func respondJSON(c *gin.Context, status int, body any) {
	c.JSON(status, body)
}

// respondError writes a JSON error body. Neither target client parses a non-200 body,
// but the body is still JSON (never HTML, never empty) as cheap hygiene for other
// clients and for our own logs.
func respondError(c *gin.Context, status int, message string) {
	c.AbortWithStatusJSON(status, gin.H{"error": message})
}
