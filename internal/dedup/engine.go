// file: internal/dedup/engine.go
// guid: 8f3a1c6e-d472-4b9a-a5e1-7c2d9f0b3e84

package dedup

import (
	"context"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/dataset"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/matcher"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var dedupTracer = otel.Tracer("audiobook-organizer/dedup")

// minFingerprintMatchSeconds: files shorter than this are publisher
// intro/outro clips, not book content — their fingerprints must not seed or
// strengthen a duplicate pair. See dedup-intro-falsepositive FINDINGS.md.
const minFingerprintMatchSeconds = 60

// partVsWholeDurationRatioMax is the duration-ratio ceiling below which a
// single-file book is treated as a plausible fragment of a multi-file book
// it is being compared against (CONS-15). Conservative on purpose: genuine
// single-file duplicates of comparable length must never be suppressed, only
// pairs where the single-file side is clearly a small slice of the whole.
// aligned with dataset/rules.go partVsWholeRatioMax (INIT-1 T8)
const partVsWholeDurationRatioMax = 0.5

// wholeBacklogCandidateLimit is the ListCandidates limit shared by every
// whole-backlog pass (Rescore, PurgeStaleCandidates). paginateCandidates hard-slices AFTER the
// similarity-desc sort, so a limit smaller than the pending backlog silently
// processes only the top-similarity subset — any op meaning "all pending
// candidates" must use this shared value and warn when it is hit exactly.
const wholeBacklogCandidateLimit = 1_000_000

// rescoreWriteBatchSize is how many re-banded candidate rows go into one
// Pebble batch during Engine.Rescore. Large enough that a whole-backlog pass
// is tens of commits rather than tens of thousands, small enough that one
// batch's memory (a marshalled candidate record each) stays bounded.
const rescoreWriteBatchSize = 500

// RescoreWriter is the narrow store surface Engine.Rescore writes through.
// *database.EmbeddingStore implements it; SetRescoreWriter swaps in a double
// so the WriteErrors > 0 path — a re-band that partly fails, which is what
// ReloadScoreConfig's honest error message reports on — is testable at all.
type RescoreWriter interface {
	UpdateCandidateScores(updates []database.CandidateScoreUpdate) (int, []int64, error)
	SyncCandidateWrites() error
}

// Engine orchestrates a 3-layer dedup system:
//   - Layer 1: Exact matching (free, instant) — same file hash, ISBN/ASIN, or near-identical titles
//   - Layer 2: Embedding similarity (cheap, ~250ms) — cosine similarity of OpenAI embeddings
//   - Layer 3: LLM review (expensive, batch only) — for ambiguous candidates
type Engine struct {
	embedStore *database.EmbeddingStore
	// rescoreWriter overrides the embedding store as Rescore's write target.
	// nil means "use embedStore"; only SetRescoreWriter sets it.
	rescoreWriter RescoreWriter
	chromemStore  database.VectorANNStore
	bookStore     Store
	embedClient   EmbedClient
	llmParser     LLMReviewer
	mergeService  *merge.Service
	// journalPut, when set, replaces embedStore.PutAutoMergeJournalEntry for
	// the merge journal writes (putJournal). Tests set it to inject a write
	// failure; production leaves it nil.
	journalPut func(database.AutoMergeJournalEntry) (string, error)
	// journalNow, when set, replaces the wall clock that stamps the merge
	// journal's keys (journalNanos). Tests set it to put two merges on one key;
	// production leaves it nil.
	journalNow func() int64

	// Thresholds (read from config or set directly)
	BookHighThreshold   float64
	BookLowThreshold    float64
	AuthorHighThreshold float64
	AuthorLowThreshold  float64
	AutoMergeEnabled    bool

	// Layer 3 ambiguous zones — candidates whose similarity falls inside these
	// ranges (inclusive) are sent to the LLM during RunLLMReviewWithHooks.
	LLMBookLow    float64
	LLMBookHigh   float64
	LLMAuthorLow  float64
	LLMAuthorHigh float64

	// LLMMaxPairsPerRun caps how many pairs a single RunLLMReviewWithHooks invocation will
	// send to the LLM. Zero means "all pending ambiguous candidates".
	LLMMaxPairsPerRun int

	// listCap overrides ambiguousListCap when positive. Unexported: tests only.
	listCap int

	// notOnDisk is audioguard.NotOnDisk. Tests about other parts of a merge,
	// whose books have no files, replace it.
	notOnDisk func(*database.Book, []database.BookFile) string

	// Background-context fields used by event-driven flows (e.g. dedup-on-import
	// subscriber, chromem hydrate). Initialised lazily in PostInit so the
	// engine doesn't need a New-time ctx and Stop can cleanly cancel
	// outstanding work. Guarded by bgMu (RWMutex — readers are subscriber
	// goroutines that snapshot the ctx; writers are PostInit and Stop).
	//
	// bgWg tracks goroutines started under bgCtx so Stop can join them and
	// confirm the Pebble read is fully finished before the store closes.
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgMu     sync.RWMutex
	bgWg     sync.WaitGroup

	// checks is the queue of per-book checks owed after an import or a rename
	// (check_queue.go).
	checks checkQueue

	// ann is the vector store's load state for books' derived hnsw and
	// chromem builds (ann_build.go).
	ann annLoad

	// stopTimeout overrides the default join timeout in Stop.  Zero means use
	// defaultHydrationStopTimeout.  Only set in tests.
	stopTimeout_ time.Duration

	// Unified scoring fields (T014).
	//
	// scoreConfig holds per-signal calibration and band thresholds for
	// unified.ComposeScore. It is REQUIRED at construction (NewEngine takes
	// it and validates it) and replaced at runtime only through
	// SetScoreConfig — the calibrate-composite op's apply path calls that
	// after persisting new bands so the live engine and the config blob
	// never disagree.
	//
	// WHY no lazy default: until 2026-09-02 this was a nil-able pointer that
	// fell back to unified.DefaultScoreConfig() on first use, and nothing in
	// production ever set it — so every configured or calibrated band
	// threshold was silently ignored in favour of the compiled-in 97/90/75/60.
	// A required value with no fallback is what makes that impossible again.
	//
	// scoreMu guards scoreConfig: SetScoreConfig runs on the op worker
	// goroutine while CheckBook/FullScan/rescore read it concurrently.
	scoreMu     sync.RWMutex
	scoreConfig unified.ScoreConfig

	// acoustidBookFileStore is the narrow interface used by T013's
	// CollectExactAcoustID; set via SetAcoustIDBookFileStore.
	acoustidBookFileStore ExactAcoustIDStore

	// lshAcoustIDStore is the narrow interface used by T013's
	// CollectLSHAcoustID; set via SetLSHStore.
	lshAcoustIDStore LSHAcoustIDStore

	// windowAcoustIDStore feeds CollectWindowAcoustIDForBook (02-PR8); set via
	// SetWindowStore. nil = the window_acoustid signal is off.
	windowAcoustIDStore WindowAcoustIDStore
	// windowStats accumulates the window collector's counts (incomparable
	// pairs among them) across every scan this engine runs.
	windowStats WindowCollectStats

	// isbnIndexStore is the narrow interface used by checkExactISBN to
	// perform O(1) prefix scans instead of O(N) full-book scans.
	// Set via SetISBNIndexStore. When nil, checkExactISBN falls back to
	// the GetAllBooks scan (safe — just slow).
	isbnIndexStore ISBNIndexStore

	// NOTE (CONC-4, docs/audits/2026-07-05-concurrency-single-threaded-hotspots.md):
	// FullScan's Layer-1 pass runs checkExactFileHash for every book
	// concurrently via taskkit.RunItems, and handleFileHashMatch /
	// autoMergeCertain / ApplyVerdicts can each call mergeService.MergeBooks
	// when auto-merge is enabled. Serialization of that unguarded
	// read-modify-write now lives INSIDE merge.Service.MergeBooks itself
	// (a sync.Mutex on the singleton Service — see its mergeMu doc comment),
	// so the Engine no longer holds its own merge lock: a Service-level guard
	// covers every caller (including the HTTP merge handlers) and cannot be
	// forgotten by a future call site the way an Engine-level wrap could.
}

// EmbedClient is the embedding surface the engine uses: books' pinned-model
// embedder over the AI router (*aicall.Embedder).
type EmbedClient interface {
	aicall.TextEmbedder
	// Capacity is how many embed requests can be in flight at once now.
	Capacity() int
	// Readiness is nil when some endpoint serves the pinned model now.
	Readiness() error
	// SubmitBatch submits items for async embedding; the vectors are stored
	// by books' embed batch handler when the batch finishes.
	SubmitBatch(ctx context.Context, items []aitypes.EmbedBatchItem) (string, error)
}

// LLMReviewer is the Layer 3 review surface: books' AI layer (*aicall.Layer).
type LLMReviewer interface {
	IsEnabled() bool
	// SubmitDedupReview submits the pairs as one dedup review batch; the
	// verdicts come back through ApplyVerdicts when it finishes.
	SubmitDedupReview(ctx context.Context, inputs []aitypes.DedupPairInput, byIndex map[int]int64) (string, error)
	// DedupReviewInFlight is the candidate IDs an unsettled review carries.
	DedupReviewInFlight(ctx context.Context) (map[int64]bool, error)
}

// NewEngine creates a Engine with sensible defaults.
// llmParser may be nil if Layer 3 LLM review should be disabled.
func NewEngine(
	embedStore *database.EmbeddingStore,
	bookStore Store,
	embedClient EmbedClient,
	llmParser LLMReviewer,
	mergeService *merge.Service,
	scoreCfg unified.ScoreConfig,
) (*Engine, error) {
	if err := scoreCfg.Validate(); err != nil {
		return nil, fmt.Errorf("dedup: invalid score config: %w", err)
	}
	return &Engine{
		embedStore:          embedStore,
		bookStore:           bookStore,
		embedClient:         embedClient,
		llmParser:           llmParser,
		mergeService:        mergeService,
		scoreConfig:         scoreCfg.Clone(),
		BookHighThreshold:   0.95,
		BookLowThreshold:    0.85,
		AuthorHighThreshold: 0.92,
		AuthorLowThreshold:  0.80,
		AutoMergeEnabled:    false,
		LLMBookLow:          0.80,
		LLMBookHigh:         0.92,
		LLMAuthorLow:        0.75,
		LLMAuthorHigh:       0.85,
		LLMMaxPairsPerRun:   200,
		notOnDisk:           audioguard.NotOnDisk,
	}, nil
}

// LookupCandidate reloads a dedup candidate by ID from the embed store.
// Returns ok=false if the candidate has been deleted or purged since initial submission.
// Used by the aijobs dedup review callback to reconstruct state after the batch completes.
func (de *Engine) LookupCandidate(id int64) (database.DedupCandidate, bool) {
	c, err := de.embedStore.GetCandidateByID(id)
	if err != nil {
		slog.Error("dedup LookupCandidate() error", "id", id, "err", err)
		return database.DedupCandidate{}, false
	}
	if c == nil {
		return database.DedupCandidate{}, false
	}
	return *c, true
}

// SetChromemStore configures the ANN vector store for Layer 2.
// When set, FindSimilar queries go through chromem instead of
// the SQLite linear scan.
func (de *Engine) SetChromemStore(cs database.VectorANNStore) {
	de.chromemStore = cs
}

// SetAcoustIDBookFileStore wires the ExactAcoustIDStore used by
// CollectExactAcoustID (T013).  In production the caller passes the same
// *database.PebbleStore as bookStore.
func (de *Engine) SetAcoustIDBookFileStore(s ExactAcoustIDStore) {
	de.acoustidBookFileStore = s
}

// SetLSHStore wires the LSHAcoustIDStore used by CollectLSHAcoustID (T013).
// In production the caller passes the same *database.PebbleStore as bookStore.
func (de *Engine) SetLSHStore(s LSHAcoustIDStore) {
	de.lshAcoustIDStore = s
}

// SetWindowStore wires the WindowAcoustIDStore the window-print collector
// reads (02-PR8). registry_wire.go resolves it from the store with
// database.AsCapability, since the decorator production uses does not carry
// the index methods. The collector stays silent until the window index has
// been built, so wiring it changes no score until then.
func (de *Engine) SetWindowStore(s WindowAcoustIDStore) {
	de.windowAcoustIDStore = s
}

// WindowStats returns the window collector's running counts.
func (de *Engine) WindowStats() *WindowCollectStats {
	return &de.windowStats
}

// windowAcoustIDConfig is the collector config the scan and rescore share.
func (de *Engine) windowAcoustIDConfig() WindowAcoustIDConfig {
	cfg := DefaultWindowAcoustIDConfig()
	cfg.Stats = &de.windowStats
	return cfg
}

// lshCandidateStore is the pair of methods AcoustIDScan's Tier-0 candidate
// lookup needs off the book store.
//
// Named rather than written inline at the call site because the two halves have
// very different reachability, and inlining averaged that away. GetBookFileByID
// is part of database.Store, so any decorator that embeds that interface
// promotes it. LookupAcoustIDCandidates is a *database.PebbleStore-only
// capability that database.Store does NOT declare (compile-probed 2026-08-19
// with `var _ interface{...} = (database.Store)(nil)`). An assertion for BOTH
// therefore takes the WORSE reachability of the two and fails on any decorator,
// and nothing in the inline spelling says which half is the weak one.
//
// de.bookStore is the server's store, which from 2026-09-13
// until 07-S3 was the server's indexedStore decorator (NewServer wrapped before
// Container.Build), and a decorator can sit there again, so the inline form WOULD
// fail then. It was written as hardening on 2026-08-19,
// when KeyStore was still the bare store. It matters because the call site's
// `if lshStore != nil` guard is
// silent -- a nil there drops the whole scan onto the O(n) segment walk with no
// log line and no error, indistinguishable from a SQLite backend.
type lshCandidateStore interface {
	LookupAcoustIDCandidates(fp []byte, maxCandidates int) ([]string, error)
	GetBookFileByID(bookID, fileID string) (*database.BookFile, error)
}

// resolveLSHCandidateStore walks the decorator chain for lshCandidateStore,
// returning nil for a genuinely non-Pebble backend (SQLite, a test double).
//
// A named function rather than an inline assertion for the same reason
// resolveVGBackfiller and resolveWarmupWaiter are: a guard that cannot reach the
// production call site does not guard it, and a test can only exercise what it
// can name.
func resolveLSHCandidateStore(s any) lshCandidateStore {
	if c, ok := database.AsCapability[lshCandidateStore](s); ok {
		return c
	}
	return nil
}

// ISBNIndexStore is the narrow interface that checkExactISBN uses to perform
// O(1) prefix-scan lookups instead of an O(N) full-book scan.
// *database.PebbleStore satisfies this interface.
// Callers set it via SetISBNIndexStore; when nil, checkExactISBN falls back
// to the full GetAllBooks scan (correct, but slow at 50 K books).
type ISBNIndexStore interface {
	// IsISBNIndexBuilt reports whether the isbn-index-build backfill op
	// has completed. The index must be fully built before being queried;
	// an unbuilt index silently returns empty results.
	IsISBNIndexBuilt() bool
	// GetBookIDsByISBNASIN returns the union of book IDs whose ISBN10,
	// ISBN13, or ASIN matches any of the supplied non-empty values.
	GetBookIDsByISBNASIN(isbn10, isbn13, asin string) ([]string, error)
}

// SetISBNIndexStore wires the ISBNIndexStore used by checkExactISBN.
// In production the caller passes the same *database.PebbleStore that
// was passed to NewEngine as bookStore.
func (de *Engine) SetISBNIndexStore(s ISBNIndexStore) {
	de.isbnIndexStore = s
}

// embeddingsEnabled reports whether the embedding layer (Layer 2) should be
// active for this engine. Both conditions must hold:
//   - an embedding client is wired (de.embedClient != nil)
//   - the global config flag DedupEmbeddingsEnabled is true (default true;
//     set false on no-internet boxes via config or the settings API)
//
// Reading config.AppConfig directly (not a construction-time snapshot) mirrors
// the pattern used by DedupReviewModel and DedupLLMAutoMergeHighConfidence so
// a runtime settings toggle takes effect on the next FullScan without a restart.
func (de *Engine) embeddingsEnabled() bool {
	return de.embedClient != nil && config.AppConfig.Dedup.EmbeddingsEnabled
}

// SetScoreConfig replaces the live unified scoring calibration. It is the
// runtime half of the single config channel: NewEngine loads the config at
// startup, and dedup.calibrate-composite's apply path calls this after it
// has persisted new band thresholds so the running engine scores on the
// same values the config blob now holds. Rejects (and keeps the previous
// config on) an invalid ScoreConfig — there is deliberately no "revert to
// defaults" input.
// SetRescoreWriter replaces the store Engine.Rescore writes re-banded rows
// through. Pass nil to go back to the embedding store. Test seam: production
// wiring never calls it.
func (de *Engine) SetRescoreWriter(w RescoreWriter) {
	de.rescoreWriter = w
}

// rescoreStore returns the effective write target for Rescore.
func (de *Engine) rescoreStore() RescoreWriter {
	if de.rescoreWriter != nil {
		return de.rescoreWriter
	}
	return de.embedStore
}

func (de *Engine) SetScoreConfig(cfg unified.ScoreConfig) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("dedup: invalid score config: %w", err)
	}
	de.scoreMu.Lock()
	de.scoreConfig = cfg.Clone()
	de.scoreMu.Unlock()
	return nil
}

// ScoreConfig returns a copy of the ScoreConfig the engine is scoring with
// right now. Every unified scoring site in this package (CheckBook's
// runUnifiedScoringForBook, the whole-backlog rescore, ScorePairsForBook)
// reads through here, so it is also the baseline the calibrate op sweeps
// around — what it reports as "production" IS what production runs. The
// returned value is a Clone: mutating it does not affect the engine.
func (de *Engine) ScoreConfig() unified.ScoreConfig {
	de.scoreMu.RLock()
	defer de.scoreMu.RUnlock()
	return de.scoreConfig.Clone()
}

// ReloadScoreConfig swaps the live ladder (SetScoreConfig) AND re-bands every
// stored pending candidate under it (Rescore with apply=true). It is the
// synchronous form, used by dedup.calibrate-composite's apply, which is
// already running inside an operation and reports the counts itself.
//
// The config PUT does NOT use this: it swaps the ladder and QUEUES the re-band
// as the dedup.rescore operation instead (internal/plugins/dedup/register.go),
// because on a production backlog (27k+ pending rows) this call takes minutes
// and an HTTP PUT must not block on it.
//
// WHY the rescore belongs with the ladder swap at all: AutoResolveCertain
// decides on the STORED band (auto_resolve.go: `if c.Band != unified.BandCertain`),
// not on a score it recomputes. So a ladder change that only swapped the
// in-memory config would leave every existing candidate row carrying the OLD
// ladder's band — lowering band_certain_min to pull more pairs into CERTAIN
// would auto-resolve none of them until some unrelated scan happened to touch
// each pair, while RAISING it would leave rows banded CERTAIN under a ladder
// that no longer calls them that, and auto-resolve would merge them anyway.
//
// FAILURE RULE (PR #3052 follow-up, D2): if the re-band fails part-way, the new
// ladder STAYS — live and, for the callers that persisted it, on disk. It
// passed the same Validate the engine applies, so "the engine rejected it" was
// never true; the failure is the re-band, and rolling the ladder back would
// leave the engine, the in-memory config and the blob disagreeing three ways.
// The error names the counts and the one remedy that finishes the job.
func (de *Engine) ReloadScoreConfig(ctx context.Context, cfg unified.ScoreConfig) (RescoreResult, error) {
	if err := de.SetScoreConfig(cfg); err != nil {
		return RescoreResult{}, err
	}
	res, err := de.Rescore(ctx, true)
	if err != nil {
		return res, fmt.Errorf("dedup: the new score ladder is live, but re-banding the stored candidates failed after %d of %d rows (the rest still carry the previous ladder's band; %s): %w",
			res.Written, res.Inspected, RescoreRemedy, err)
	}
	if res.WriteErrors > 0 {
		return res, fmt.Errorf("dedup: the new score ladder is live, but %d of %d changed candidate rows could not be re-banded (they still carry the previous ladder's band; see the per-row warnings and %s)", res.WriteErrors, res.Changed, RescoreRemedy)
	}
	logger.InfoCtx(ctx, "dedup: score config reloaded and stored candidates re-banded",
		"certain", cfg.BandCertainMin, "high", cfg.BandHighMin,
		"medium", cfg.BandMediumMin, "review", cfg.BandReviewMin,
		"inspected", res.Inspected, "changed", res.Changed, "skipped", res.Skipped,
		"band_deltas", res.BandDeltas)
	return res, nil
}

// RescoreRemedy is the operator instruction every partial-re-band message ends
// with. Five messages used to name a bare `dedup.rescore` command that did not
// exist. It does now, and both real paths are named here, in the order an
// operator should prefer them:
//
//  1. The OPERATION (internal/plugins/dedup/rescore_op.go), reachable via
//     POST /api/core/v1/tasks/definitions/books.dedup.rescore/runs. It shares dedup.full-scan's ConcurrencyKey,
//     so it waits for a running scan instead of interleaving writes with it,
//     and it shows up in the operations UI with progress and a red/green
//     outcome. This is the one to use.
//  2. The HTTP endpoint (internal/server/wire_dedup_routes.go), which does the
//     same work INLINE in the request and does NOT take the scan's key. It is
//     the fallback for when the ops registry is unavailable — which is exactly
//     one of the cases these messages are reporting.
const RescoreRemedy = `queue it as an operation: POST /api/core/v1/tasks/definitions/books.dedup.rescore/runs {"mode":"live"} — or, if you need it inline, POST /api/v1/dedup/rescore {"apply":true}`

// HydrateStats is the full per-bucket accounting for one HydrateChromem run.
//
// WHY a struct instead of the two bare hydrated counts this used to return:
// on 2026-08-29 production read 39,658 `emb:` book rows and put 17,706 of them
// into the graph. 21,952 vanished, and exactly ONE of them (a stale-model row)
// was reported anywhere. The other four book skip paths incremented nothing
// and logged nothing, so an operator comparing the ANN store's truth_count to
// its graph_count could not tell "correctly filtered" from "silently broken".
// Every `continue` in the loops below now has a named bucket here, and the
// identity
//
//	BookRows == BooksAccounted()   (and AuthorRows == AuthorsAccounted())
//
// holds for any run that read every row, so a future skip path added without a
// counter breaks the identity instead of quietly widening the mystery.
//
// The identity does NOT hold when HydrateChromem returned early on context
// cancellation — the remaining rows were never classified. Callers that assert
// on it must use a live context.
type HydrateStats struct {
	// BookRows is how many "book" embedding rows were read from the store —
	// rows that DECODED. See BookRowsUndecodable for the rest.
	BookRows int
	// BookRowsUndecodable counts rows the store dropped before this function
	// ever saw them, because their record would not unmarshal. They are not
	// in BookRows and so cannot appear in any bucket below; without this
	// field they would be invisible to the accounting AND would silently make
	// book_rows disagree with the ANN store's truth_count (which counts raw
	// keys and never unmarshals) — the exact two numbers an operator is told
	// to diff. Always actionable: a corrupt row is a live book with no route
	// into dedup.
	BookRowsUndecodable int
	// BooksHydrated is how many of them reached the ANN index.
	BooksHydrated int
	// BooksEmptyVector counts rows whose stored vector decoded to zero
	// elements — nothing to mirror. A row here is corrupt or was written
	// before the vector was populated.
	BooksEmptyVector int
	// BooksStaleModel counts rows stamped with a different model than the
	// wired embed client. Re-embeddable if the book still exists.
	BooksStaleModel int
	// BooksOrphaned counts rows whose book ID no longer resolves at all
	// (GetBookByID returned nil with no error — the book was hard-deleted or
	// merged away). These are DEAD WEIGHT: no re-embed can ever reach them,
	// because the entity they describe is gone, so they will be skipped on
	// every restart forever while still occupying space in the embedding
	// table. This is the cleanup signal the stale-model warning below already
	// promised ("or a future orphan-embedding cleanup") — the book-side
	// counterpart of what dedup.cleanup-orphan-author-embeddings does for
	// authors. Surfacing the count is deliberately all this does; deleting
	// the rows is a separate op's job.
	BooksOrphaned int
	// BooksLookupError counts rows whose book lookup returned an ERROR
	// (Pebble I/O, JSON unmarshal, book_sig hydrate failure). Kept apart from
	// BooksOrphaned because the two mean opposite things: an orphan is a
	// correct, permanent skip, while a lookup error is a transient or
	// corrupt-data fault that drops a LIVE book out of dedup. The old code
	// discarded the error and folded both into one silent `continue`.
	BooksLookupError int
	// FirstBookLookupError is the first error behind BooksLookupError, kept
	// as a bounded sample: per-row logging would emit ~22K lines on the
	// production library, but a bare count gives nobody anything to debug.
	FirstBookLookupError error
	// BooksNonPrimary counts rows for non-primary version-group members.
	// This bucket is INTENTIONAL and expected to be large — non-primary
	// versions must not participate in dedup matching.
	BooksNonPrimary int
	// BooksMirrorError counts rows that passed every filter but whose write
	// INTO the ANN store failed. Without this bucket BooksHydrated would mean
	// "we tried", not "it arrived": mirrorBookToChromem used to be
	// best-effort and swallowed its Upsert error, so a failed write still
	// incremented the hydrated count and the summary log claimed a row was in
	// the graph when it was not. It now returns that failure and this bucket
	// counts it. This repo has seen exactly that failure in the wild —
	// the author-upsert warning (then logged as `dedup chromem upsert
	// author`) chased through PRs
	// #1862/#1865/#1866. Always actionable: a live book fell out of dedup.
	BooksMirrorError int

	// AuthorRows is how many "author" embedding rows decoded.
	AuthorRows int
	// AuthorRowsUndecodable counts author rows dropped by the store as
	// unparseable. See BookRowsUndecodable.
	AuthorRowsUndecodable int
	// AuthorsHydrated is how many of them reached the ANN index.
	AuthorsHydrated int
	// AuthorsEmptyVector counts author rows with a zero-length vector.
	AuthorsEmptyVector int
	// AuthorsStaleModel counts author rows stamped with a different model.
	AuthorsStaleModel int
	// AuthorsMirrorError counts author rows whose ANN-store write failed.
	// See BooksMirrorError.
	AuthorsMirrorError int
	// FirstMirrorError is the first ANN-store write failure from either loop,
	// kept as a bounded sample for the same reason as FirstBookLookupError.
	FirstMirrorError error

	// Incomplete is true when the run stopped early (context cancelled or
	// timed out) and therefore did NOT classify every row. It is the flag
	// that keeps a nonzero books_unaccounted from being misread as an
	// uncounted skip path: on an incomplete run the leftover is simply rows
	// the loop never reached. The 30-minute hydrate timeout on a 39K-row
	// library is exactly when an operator most wants to know how far it got,
	// so the accounting line is emitted on this path too.
	Incomplete bool
	//
	// NOTE — there is deliberately no AuthorsOrphaned bucket. The author loop
	// has no existence check at all, so orphaned author rows whose model DOES
	// match are mirrored into the index rather than skipped, and there is no
	// loss to account for. Adding a guard here would be wrong twice over:
	// PebbleStore.GetAuthorByID follows a tombstone redirect for merged
	// authors, so it returns the CANONICAL author (non-nil) for a merged-away
	// ID and would never flag one; and the sound check (membership in
	// GetAllAuthors()'s literal author:N enumeration) is already implemented
	// by the dedup.cleanup-orphan-author-embeddings op, which owns author
	// orphan detection. See internal/plugins/dedup/cleanup_orphan_author_embeddings.go.
}

// BooksAccounted returns the sum of every book bucket. Equals BookRows on a
// run that classified every row.
func (s HydrateStats) BooksAccounted() int {
	return s.BooksHydrated + s.BooksEmptyVector + s.BooksStaleModel +
		s.BooksOrphaned + s.BooksLookupError + s.BooksNonPrimary +
		s.BooksMirrorError
}

// AuthorsAccounted returns the sum of every author bucket. Equals AuthorRows
// on a run that classified every row.
func (s HydrateStats) AuthorsAccounted() int {
	return s.AuthorsHydrated + s.AuthorsEmptyVector + s.AuthorsStaleModel +
		s.AuthorsMirrorError
}

// BooksSkipped is how many CLASSIFIED rows did not reach the index. On a
// complete run that equals BookRows - BooksHydrated; on an incomplete one it
// deliberately excludes rows the loop never reached, which were not skipped,
// just never looked at.
func (s HydrateStats) BooksSkipped() int { return s.BooksAccounted() - s.BooksHydrated }

// AuthorsSkipped is the author-side counterpart of BooksSkipped.
func (s HydrateStats) AuthorsSkipped() int { return s.AuthorsAccounted() - s.AuthorsHydrated }

// HydrateChromem walks the SQLite embedding rows and copies any that are
// missing from the chromem ANN index. Run once at startup to bring chromem
// into sync with the canonical SQLite table — without this step, a fresh
// chromem dir (or one that fell behind because writes only went to SQLite)
// will return zero matches and Layer 2 silently degrades to "no candidates".
//
// Books that no longer exist or are non-primary version-group members are
// skipped; the embedding table may contain stale rows that EmbedBook would
// have cleaned up on its next visit. Rows stamped with a different model
// than the currently-wired embed client are also skipped — mirroring one
// would only fail the ANN store's dimension check (e.g. after a model
// cutover) and log a warning for no benefit. Orphaned rows left behind by a
// merge/delete (the entity no longer exists to re-embed) hit their own guard,
// since a re-embed can never reach them either; the vector just sits inert in
// the embedding table instead of spamming logs every restart.
//
// EVERY skip above is counted into the returned HydrateStats and reported in
// one summary log line, so the gap between rows read and rows indexed is fully
// explained by named buckets. Errors on individual rows are counted but never
// abort the hydrate — partial coverage is better than no coverage.
func (de *Engine) HydrateChromem(ctx context.Context) (HydrateStats, error) {
	var stats HydrateStats
	if de.chromemStore == nil || de.embedStore == nil {
		return stats, nil
	}

	// Counted form: len(bookEmbeds) is not the number of rows the prefix
	// holds, because a record that will not unmarshal is dropped inside the
	// store. That drop is what makes book_rows and the ANN store's
	// truth_count (raw key count, no unmarshal) disagree, so the operator we
	// send to diff them needs the delta named. See BookRowsUndecodable.
	bookEmbeds, undecodableBooks, err := de.embedStore.ListByTypeCounted("book")
	if err != nil {
		stats.Incomplete = true
		de.logHydrateAccounting(ctx, stats)
		return stats, fmt.Errorf("list book embeddings: %w", err)
	}
	stats.BookRowsUndecodable = undecodableBooks
	stats.BookRows = len(bookEmbeds)
	for _, e := range bookEmbeds {
		if err := ctx.Err(); err != nil {
			stats.Incomplete = true
			de.logHydrateAccounting(ctx, stats)
			return stats, err
		}
		verdict, book, err := de.classifyBookRow(e)
		switch verdict {
		case annEmptyVector:
			stats.BooksEmptyVector++
			continue
		case annStaleModel:
			stats.BooksStaleModel++
			continue
		case annLookupError:
			stats.BooksLookupError++
			if stats.FirstBookLookupError == nil {
				stats.FirstBookLookupError = err
			}
			continue
		case annOrphaned:
			stats.BooksOrphaned++
			continue
		case annNonPrimary:
			stats.BooksNonPrimary++
			continue
		}
		// The mirror error is counted, not dropped: BooksHydrated must mean
		// "reached the graph", not "we tried". See BooksMirrorError.
		if err := de.mirrorBookToChromem(ctx, book, e.Vector); err != nil {
			stats.BooksMirrorError++
			if stats.FirstMirrorError == nil {
				stats.FirstMirrorError = err
			}
			continue
		}
		stats.BooksHydrated++
	}

	// Incomplete + log here too: an author-list failure would otherwise
	// discard a fully computed book accounting with no line emitted at all.
	authorEmbeds, undecodableAuthors, err := de.embedStore.ListByTypeCounted("author")
	if err != nil {
		stats.Incomplete = true
		de.logHydrateAccounting(ctx, stats)
		return stats, fmt.Errorf("list author embeddings: %w", err)
	}
	stats.AuthorRowsUndecodable = undecodableAuthors
	stats.AuthorRows = len(authorEmbeds)
	for _, e := range authorEmbeds {
		if err := ctx.Err(); err != nil {
			stats.Incomplete = true
			de.logHydrateAccounting(ctx, stats)
			return stats, err
		}
		switch de.classifyAuthorRow(e) {
		case annEmptyVector:
			stats.AuthorsEmptyVector++
			continue
		case annStaleModel:
			stats.AuthorsStaleModel++
			continue
		}
		// No orphan guard here on purpose — see the note on HydrateStats.
		if err := de.mirrorAuthorToChromem(ctx, e.EntityID, e.Vector); err != nil {
			stats.AuthorsMirrorError++
			if stats.FirstMirrorError == nil {
				stats.FirstMirrorError = err
			}
			continue
		}
		stats.AuthorsHydrated++
	}

	de.logHydrateAccounting(ctx, stats)
	return stats, nil
}

// annVerdict is the hydrate rule's decision for one embedding row: whether it
// belongs in the ANN index and, if not, which HydrateStats bucket it lands in.
// HydrateChromem and the stale-snapshot reconcile (ann_reconcile.go) both
// classify with classifyBookRow and classifyAuthorRow, so the two can never
// disagree about what the index should hold.
type annVerdict int

const (
	annIndex annVerdict = iota
	annEmptyVector
	annStaleModel
	annOrphaned
	annLookupError
	annNonPrimary
)

// classifyBookRow applies the hydrate rules to one "book" embedding row, in
// HydrateChromem's order: empty vector, stale model, book lookup (error, then
// orphan), non-primary version. It returns the book for annIndex (its
// metadata goes into the index) and the lookup error for annLookupError.
func (de *Engine) classifyBookRow(e database.Embedding) (annVerdict, *database.Book, error) {
	if v := de.classifyRowVector(e); v != annIndex {
		return v, nil, nil
	}
	// GetBookByID returns (nil, nil) for a missing key and (nil, err) for a
	// real fault — verified against PebbleStore.GetBookByID, which maps
	// pebble.ErrNotFound to a bare nil rather than a sentinel. The two cases
	// are counted separately: see BooksOrphaned/BooksLookupError.
	book, err := de.bookStore.GetBookByID(e.EntityID)
	if err != nil {
		return annLookupError, nil, fmt.Errorf("book %s: %w", e.EntityID, err)
	}
	if v := classifyRowBook(book); v != annIndex {
		return v, nil, nil
	}
	return annIndex, book, nil
}

// classifyKnownBookRow is classifyBookRow for a caller that already holds the
// row's book (prepBookEmbed's cache hit), so there is no lookup to fail and
// no error to return. It applies the same rules in the same order.
func (de *Engine) classifyKnownBookRow(e database.Embedding, book *database.Book) annVerdict {
	if v := de.classifyRowVector(e); v != annIndex {
		return v
	}
	return classifyRowBook(book)
}

// classifyRowVector applies the rules that need only the embedding row: empty
// vector, then stale model. annIndex means the row passes them.
func (de *Engine) classifyRowVector(e database.Embedding) annVerdict {
	if len(e.Vector) == 0 {
		return annEmptyVector
	}
	if !de.embeddingModelMatches(e.Model) {
		return annStaleModel
	}
	return annIndex
}

// classifyRowBook applies the rules on the row's book: orphan (no book), then
// non-primary version. annIndex means the book passes them.
func classifyRowBook(book *database.Book) annVerdict {
	if book == nil {
		return annOrphaned
	}
	// Skip non-primary versions — they should not participate in dedup
	// matches and the on-disk row is stale.
	if book.IsPrimaryVersion != nil && !*book.IsPrimaryVersion {
		return annNonPrimary
	}
	return annIndex
}

// classifyAuthorRow applies the hydrate rules to one "author" embedding row:
// empty vector, then stale model. There is no orphan rule; see the note on
// HydrateStats.
func (de *Engine) classifyAuthorRow(e database.Embedding) annVerdict {
	return de.classifyRowVector(e)
}

// logHydrateAccounting emits the one summary line that explains the whole gap
// between rows read and rows indexed.
//
// One line, not one per row: the production library skips ~22K book rows per
// hydrate, so per-row logging is not an option. It is also not one line per
// bucket — an operator reading this is diffing it against the ANN store's
// truth_count/graph_count pair, and that arithmetic only works if every bucket
// is in front of them at once. This replaces the old stale-model-only warning,
// which reported 1 of the 21,952 rows production was dropping.
//
// Severity carries the actionability: WARN when a bucket that wants a human
// (stale-model rows to re-embed, orphaned rows to clean up, lookup errors that
// dropped a live book) is non-empty, INFO when the only skips are the
// intentional ones. Non-primary and empty-vector rows alone are not a problem.
func (de *Engine) logHydrateAccounting(ctx context.Context, stats HydrateStats) {
	args := []any{
		"book_rows", stats.BookRows,
		"book_rows_undecodable", stats.BookRowsUndecodable,
		"books_hydrated", stats.BooksHydrated,
		"books_empty_vector", stats.BooksEmptyVector,
		"books_stale_model", stats.BooksStaleModel,
		"books_orphaned", stats.BooksOrphaned,
		"books_lookup_error", stats.BooksLookupError,
		"books_non_primary", stats.BooksNonPrimary,
		"books_mirror_error", stats.BooksMirrorError,
		"books_unaccounted", stats.BookRows - stats.BooksAccounted(),
		"author_rows", stats.AuthorRows,
		"author_rows_undecodable", stats.AuthorRowsUndecodable,
		"authors_hydrated", stats.AuthorsHydrated,
		"authors_empty_vector", stats.AuthorsEmptyVector,
		"authors_stale_model", stats.AuthorsStaleModel,
		"authors_mirror_error", stats.AuthorsMirrorError,
		"authors_unaccounted", stats.AuthorRows - stats.AuthorsAccounted(),
		// On an incomplete run the unaccounted totals are rows the loop never
		// reached, NOT an uncounted skip path. Read them together.
		"incomplete", stats.Incomplete,
		// Makes a zero in the stale-model buckets self-describing.
		// embeddingModelMatches returns true unconditionally when no embed
		// client is wired, so with model_check_active=false those buckets are
		// structurally 0 and prove nothing — the check did not run.
		"model_check_active", de.embedClient != nil,
	}
	if stats.FirstBookLookupError != nil {
		args = append(args, "first_book_lookup_error", stats.FirstBookLookupError)
	}
	if stats.FirstMirrorError != nil {
		args = append(args, "first_mirror_error", stats.FirstMirrorError)
	}

	// BooksNonPrimary is the only bucket deliberately left out: it is the one
	// skip that is both correct and expected to be large. Empty-vector rows
	// ARE actionable despite looking benign — a row with no vector is corrupt
	// or was written before its vector landed, so a live primary book is
	// silently absent from the graph, which is the same shape of problem as a
	// lookup fault.
	//
	// The accounting identity is part of the predicate, not just of the unit
	// test. A future skip path added with no counter is exactly the defect
	// this whole function exists to make visible, and a test cannot see a
	// skip path that does not exist yet — so a nonzero unaccounted total has
	// to raise the line's severity at runtime. Suppressed on an incomplete
	// run, where the leftover is rows never reached rather than rows lost.
	unaccounted := !stats.Incomplete &&
		(stats.BookRows != stats.BooksAccounted() || stats.AuthorRows != stats.AuthorsAccounted())
	actionable := stats.BooksStaleModel > 0 || stats.AuthorsStaleModel > 0 ||
		stats.BooksOrphaned > 0 || stats.BooksLookupError > 0 ||
		stats.BooksEmptyVector > 0 || stats.AuthorsEmptyVector > 0 ||
		stats.BooksMirrorError > 0 || stats.AuthorsMirrorError > 0 ||
		stats.BookRowsUndecodable > 0 || stats.AuthorRowsUndecodable > 0 ||
		stats.Incomplete || unaccounted
	if actionable {
		// Stale-model rows are candidates for a re-embed (the entity is real
		// and just missed a backfill pass). Orphaned rows are candidates for
		// an orphan-embedding cleanup (the entity was merged/deleted and the
		// row is dead weight that no re-embed can reach). Lookup errors,
		// mirror errors and empty vectors all mean a LIVE book fell out of
		// dedup and should be investigated, not cleaned up. This line is the
		// trigger to go look, not a fire-and-forget skip.
		logger.WarnCtx(ctx, "chromem hydrate accounting: rows skipped that want attention (re-embed, orphan cleanup, or a fault)", args...)
		return
	}
	logger.InfoCtx(ctx, "chromem hydrate accounting", args...)
}

// CheckBook runs Layer 1 (exact) and Layer 2 (embedding) dedup checks for a book.
// Returns true if the book was auto-merged (Layer 1 only, when AutoMergeEnabled).
// Honors ctx cancellation so the dedup-on-import hook can bail immediately
// when the server is shutting down, rather than racing Pebble close.
func (de *Engine) CheckBook(ctx context.Context, bookID string) (bool, error) {
	_, span := dedupTracer.Start(ctx, "dedup.check_book",
		trace.WithAttributes(
			attribute.String("book_id", bookID),
		))
	defer span.End()

	if err := ctx.Err(); err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.Bool("error", true))
		return false, err
	}
	book, err := de.bookStore.GetBookByID(bookID)
	if err != nil {
		err := fmt.Errorf("get book %s: %w", bookID, err)
		span.RecordError(err)
		span.SetAttributes(attribute.Bool("error", true))
		return false, err
	}
	if book == nil {
		err := fmt.Errorf("book %s not found", bookID)
		span.RecordError(err)
		span.SetAttributes(attribute.Bool("error", true), attribute.Bool("not_found", true))
		return false, err
	}

	// Resolve author name
	authorName := ""
	if book.AuthorID != nil {
		author, err := de.bookStore.GetAuthorByID(*book.AuthorID)
		if err == nil && author != nil {
			authorName = author.Name
		}
	}

	// --- Layer 1: Exact matching ---
	merged, err := de.checkExactFileHash(ctx, book, authorName)
	if err != nil {
		logger.ErrorCtx(ctx, "dedup file hash check error for", "bookID", bookID, "err", err)
	}
	if merged {
		span.SetAttributes(attribute.Bool("merged", true))
		return true, nil
	}

	if err := de.checkExactISBN(ctx, book); err != nil {
		logger.ErrorCtx(ctx, "dedup ISBN check error for", "bookID", bookID, "err", err)
	}

	if err := de.checkExactMetadataSourceHash(ctx, book); err != nil {
		logger.ErrorCtx(ctx, "dedup metadata-source-hash check error for", "bookID", bookID, "err", err)
	}

	if err := de.checkExactTitle(ctx, book, authorName); err != nil {
		logger.ErrorCtx(ctx, "dedup title check error for", "bookID", bookID, "err", err)
	}

	if err := de.checkDurationMatch(ctx, book, authorName); err != nil {
		logger.ErrorCtx(ctx, "dedup duration check error for", "bookID", bookID, "err", err)
	}

	// --- Layer 2: Embedding similarity ---
	if de.embeddingsEnabled() {
		if _, err := de.EmbedBook(ctx, bookID); err != nil {
			logger.ErrorCtx(ctx, "dedup embed book error for", "bookID", bookID, "err", err)
		} else if !isNonPrimaryVersion(book) {
			// Non-primary books get embedded above (calibration/QA datapoint)
			// but never seed new dedup candidates — that stays primary-only.
			if err := de.findSimilarBooks(ctx, bookID); err != nil {
				logger.ErrorCtx(ctx, "dedup similarity search error for", "bookID", bookID, "err", err)
			}
		}
	}

	// --- Unified composite scoring (T014) ---
	// Run the full collector suite for all candidate pairs that the above
	// layers produced, compose a single score via ComposeScore, and persist
	// ScoreBreakdown/Band/FormulaVersion alongside the existing
	// Layer/Similarity fields for backward compat.
	//
	// WHY after layers 1+2: embedding top-K results are required as the
	// candidate source for CollectMetaFuzzy (TASK-014 constraint: never O(N²)
	// title scan).  Running the unified pass here guarantees the embedding is
	// available.
	if err := de.runUnifiedScoringForBook(ctx, book, authorName, de.ScoreConfig()); err != nil {
		logger.ErrorCtx(ctx, "dedup unified scoring error for", "bookID", bookID, "err", err)
	}

	return false, nil
}

// ─── unified scoring orchestration (T014) ────────────────────────────────────

// runUnifiedScoringForBook retrieves the embedding candidates for book (those
// written by findSimilarBooks in the same CheckBook/FullScan pass), then for
// each candidate pair:
//
//  1. Calls PairEligibility — drops suppressed pairs immediately.
//  2. Runs all collectors: exact-file, ISBN/ASIN, metadata-source-hash,
//     embedding (from stored similarity result), duration, metadata-fuzzy
//     (over embedding+LSH candidate IDs only — no O(N²) title scan), and the
//     T013 acoustid collectors (exact + LSH).
//  3. Calls unified.ComposeScore over the collected signals.
//  4. Persists the result by upserting via embedStore.UpsertCandidate, filling
//     ScoreBreakdown, Band, and FormulaVersion (T015 fields).  The existing
//     Layer and Similarity fields are also populated for backward compat:
//     Similarity = Score/100, Layer derived from the strongest primary signal.
//
// This method is best-effort: errors are logged at Debug level and do not abort
// the scan — the existing per-layer candidates written by the earlier checks
// remain valid.
//
// cfg is the score ladder to band under, passed in rather than read from
// de.ScoreConfig() here: FullScan shards this across NumCPU workers, and a
// ladder swap (PUT /api/v1/config, calibrate apply) landing mid-scan would
// otherwise band the first N books under one ladder and the rest under
// another, with nothing in the rows saying which. The caller snapshots the
// config once per scan (FullScan) or per call (CheckBook) so one pass is one
// ladder.
func (de *Engine) runUnifiedScoringForBook(ctx context.Context, book *database.Book, authorName string, cfg unified.ScoreConfig) error {
	if de.embedStore == nil {
		return nil
	}

	// Load pending candidates for this specific book via the entity secondary
	// index — O(k) where k is candidates for this book, not O(N) over all rows.
	bookCandidates, err := de.embedStore.ListCandidatesForEntity("book", book.ID, "pending")
	if err != nil {
		return fmt.Errorf("runUnifiedScoringForBook: list candidates: %w", err)
	}

	// Build the set of other-book IDs this book is paired with.
	// Keep each pair's candidate-record ID so the eligibility backstop below can
	// DELETE a suppressed pair rather than merely skip re-scoring it.
	type candRef struct {
		otherID string
		candID  int64
	}
	var embeddingCandIDs []candRef
	for _, c := range bookCandidates {
		// A manual candidate (a pair a human enqueued for review) is not this
		// pass's to judge. The suppression branches below would DELETE it —
		// the same-version-group and identifier-conflict shapes are exactly
		// the pairs a human enqueues to look at — and re-scoring would hand it
		// a band, which is what auto-resolve and band-scoped bulk merge select
		// on. Leave it exactly as the human filed it.
		if database.IsManualCandidate(c) {
			continue
		}
		otherID := c.EntityBID
		if c.EntityBID == book.ID {
			otherID = c.EntityAID
		}
		embeddingCandIDs = append(embeddingCandIDs, candRef{otherID: otherID, candID: c.ID})
	}

	if len(embeddingCandIDs) == 0 {
		return nil
	}

	embCfg := DefaultEmbeddingCollectorConfig()
	// DEDUP-2/3: resolve the active embedding model's per-model thresholds
	// (falls back to the engine's BookHighThreshold/BookLowThreshold fields for
	// any model without a calibrated override — byte-for-byte unchanged).
	embHigh, embLow := de.resolvedBookThresholds()
	embCfg.HighThreshold = embHigh
	embCfg.LowThreshold = embLow
	durCfg := DefaultDurationCollectorConfig()
	fuzCfg := DefaultMetaFuzzyConfig()
	lshCfg := DefaultLSHAcoustIDConfig()

	// Get the book's files once for acoustid collectors.
	bookFiles, _ := de.bookStore.GetBookFiles(book.ID)

	// PH-3a: hoist book-only collectors outside the per-candidate loop.
	// Each collector queries the DB once for `book` and returns signals for ALL
	// of its pending candidates; we filter per candidate inside the loop below.
	// Running these N times (once per candidate) multiplied DB reads by N.
	allExactHashSigs, _ := CollectExactFileHash(de.bookStore, book)
	// Indexed ISBN/ASIN when the index is built (O(matches)); O(N) scan fallback
	// otherwise. Passing ctx makes the scan cancellable mid-flight (#19).
	allISBNSigs, _ := CollectISBNASIN(ctx, de.bookStore, de.isbnIndexStore, book)
	allMetaSrcSigs, _ := CollectMetaSrcHash(de.bookStore, book)
	allDurationSigs, _ := collectDuration(de.bookStore, de.tagger(ctx), nil, book, durCfg)

	// AcoustID: collect across all bookFiles once (same hoist rationale).
	var allExactAcoustSigs, allLSHAcoustSigs []unified.Signal
	if de.acoustidBookFileStore != nil {
		for _, bf := range bookFiles {
			sigs, _ := CollectExactAcoustID(de.acoustidBookFileStore, &bf, book.ID)
			allExactAcoustSigs = append(allExactAcoustSigs, sigs...)
		}
	}
	if de.lshAcoustIDStore != nil {
		for _, bf := range bookFiles {
			sigs, _ := CollectLSHAcoustID(de.lshAcoustIDStore, &bf, book.ID, lshCfg)
			allLSHAcoustSigs = append(allLSHAcoustSigs, sigs...)
		}
	}
	// Window prints (02-PR8): one signal per candidate book across all of
	// this book's files, so the supporting boost is added once per pair.
	allWindowAcoustSigs := CollectWindowAcoustIDForBook(de.windowAcoustIDStore, bookFiles, book.ID, de.windowAcoustIDConfig())

	// PH-3b: build O(1) embedding map so the per-candidate inner scan
	// (previously O(k)) becomes a single map lookup.
	// Index both directions so lookup works regardless of which side is EntityA.
	embeddingMap := make(map[pairKey]float64, len(bookCandidates))
	for _, c := range bookCandidates {
		if c.Layer == "embedding" && c.Similarity != nil {
			embeddingMap[pairKey{c.EntityAID, c.EntityBID}] = *c.Similarity
			embeddingMap[pairKey{c.EntityBID, c.EntityAID}] = *c.Similarity
		}
	}

	// Bundle the per-book precomputed signal batches so the per-pair gather can be
	// shared verbatim with dedup.rescore-labeled-examples (ScorePairsForBook).
	// Reusing the SAME collectPairSignals helper is what keeps the two scoring
	// paths bit-identical — there is no second copy of the collection logic.
	batches := pairSignalBatches{
		exactHashSigs:    allExactHashSigs,
		isbnSigs:         allISBNSigs,
		metaSrcSigs:      allMetaSrcSigs,
		durationSigs:     allDurationSigs,
		exactAcoustSigs:  allExactAcoustSigs,
		lshAcoustSigs:    allLSHAcoustSigs,
		windowAcoustSigs: allWindowAcoustSigs,
		embeddingMap:     embeddingMap,
		embCfg:           embCfg,
		fuzCfg:           fuzCfg,
		authorName:       authorName,
	}

	// C7: accumulate suppression outcomes across the whole per-book scan so ONE
	// Info summary (with per-reason counts) survives at the end, instead of the
	// suppression reasons from PairEligibility being discarded into per-pair
	// Debug lines that are invisible at default log level.
	suppressedByReason := map[string]int{}
	suppressedDeleted := 0
	suppressedDeleteFailures := 0

	// H1 (2026-07 error-correction sweep): GetBookByID errors for a candidate
	// ref used to be a bare `continue` — indistinguishable from "candidate no
	// longer exists" and invisible at any log level. Track how many candidate
	// lookups fail for this book's scan and emit ONE summary Warn below so a
	// store-level problem (e.g. transient Pebble read errors) shows up instead
	// of silently shrinking the candidate set.
	candidateLookupErrs := 0

	for _, ref := range embeddingCandIDs {
		// Cancellation check per-candidate, not just per-book: a single book
		// with an unusually large pending-candidate set can otherwise run
		// for a long time after the caller (FullScan) has already given up
		// on this scan, making op cancellation unresponsive. See the
		// 2026-07-05 incident where a full-scan cancel took 90+s and
		// required a hard service restart.
		if ctx.Err() != nil {
			return ctx.Err()
		}

		candID := ref.otherID
		otherBook, err := de.bookStore.GetBookByID(candID)
		if err != nil {
			candidateLookupErrs++
		}
		if err != nil || otherBook == nil {
			continue
		}
		if identifiersRuleOut(book, otherBook) {
			logger.DebugCtx(ctx, "dedup unified: identifier-conflicting pair → delete",
				"book", book.ID, "other", candID, "cand", ref.candID)
			if err := de.deleteCandidate(ctx, ref.candID); err != nil {
				logger.DebugCtx(ctx, "dedup unified: delete identifier-conflicting candidate failed",
					"cand", ref.candID, "err", err)
			}
			continue
		}

		// 1. Eligibility pre-filter. A suppressed pair (chapter cross-pair, same
		// version group, distinct series volume) is not just skipped — it is
		// DELETED, so it can't survive re-scoring forever. This is the backstop
		// for any emitter (incl. LSH/AcoustID) that lacks the emit-time guard.
		ok, suppressors := PairEligibility(book, otherBook)
		if !ok {
			for _, reason := range suppressors {
				suppressedByReason[reason]++
			}
			logger.DebugCtx(ctx, "dedup unified: suppressed pair → delete",
				"book", book.ID, "other", candID,
				"cand", ref.candID, "suppressors", suppressors)
			if err := de.deleteCandidate(ctx, ref.candID); err != nil {
				suppressedDeleteFailures++
				logger.DebugCtx(ctx, "dedup unified: delete suppressed candidate failed",
					"cand", ref.candID, "err", err)
			} else {
				suppressedDeleted++
			}
			continue
		}

		// 2. Collect signals from all available collectors. Shared verbatim with
		// dedup.rescore-labeled-examples (ScorePairsForBook) via collectPairSignals
		// so both scoring paths gather identical evidence for a pair.
		signals := de.collectPairSignals(book, candID, batches)

		if len(signals) == 0 {
			continue
		}

		// Tag same-cleaned-path pairs (CHAPTER-SUBFOLDER-NN-ROWS, 2026-09-25)
		// with the non-scoring SigSamePath signal, purely for the review UI —
		// it never changes the composed score or band. Whatever band the real
		// signals earn (routinely CERTAIN for two rows pointing at identical
		// file content) is still gated out of every automated merge path by
		// SamePathPair — see autoResolveEligible, handleFileHashMatch,
		// ApplyVerdicts, and PurgeStaleCandidates' same-dir rule.
		if SamePathPair(book, otherBook) {
			signals = append(signals, unified.Signal{
				Kind:       unified.SigSamePath,
				Raw:        1,
				Confidence: 0,
				Evidence:   samePathEvidence,
			})
		}

		// 3. Compose score.
		canonicalPair := canonicalPairIDs(book.ID, candID)
		composed := unified.ComposeScore(signals, nil, cfg, canonicalPair)

		// Skip pairs below the review threshold — not worth persisting.
		if composed.Band == "" {
			continue
		}

		// 4. Persist: upsert with unified fields + back-compat Layer/Similarity.
		sim := composed.Score / 100.0
		layer := bestLayerFromSignals(signals)
		if err := de.upsertCandidateWithLiveLabel(ctx, database.DedupCandidate{
			EntityType:     "book",
			EntityAID:      canonicalPair[0],
			EntityBID:      canonicalPair[1],
			Layer:          layer,
			Similarity:     &sim,
			Status:         "pending",
			ScoreBreakdown: &composed,
			Band:           composed.Band,
			FormulaVersion: composed.Formula,
		}); err != nil {
			logger.DebugCtx(ctx, "dedup unified: upsert error",
				"book", book.ID, "other", candID, "err", err)
		}
	}

	// C7: one Info summary per scan with the per-reason suppression breakdown
	// (the per-pair Debug lines above are invisible at default log level, so
	// without this the DELETE of suppressed candidates was effectively silent).
	if suppressedDeleted > 0 || suppressedDeleteFailures > 0 {
		logger.InfoCtx(ctx, "dedup unified: suppressed candidates deleted",
			"book", book.ID,
			"deleted", suppressedDeleted,
			"by_reason", suppressedByReason,
		)
	}
	if suppressedDeleteFailures > 0 {
		logger.WarnCtx(ctx, "dedup unified: suppressed candidate deletes failed",
			"book", book.ID,
			"failures", suppressedDeleteFailures,
		)
	}

	// H1: surface candidate-book lookup errors that used to be a silent
	// `continue` — a nonzero count here means some pairs were skipped for
	// this book because the store couldn't read the OTHER side, not because
	// the candidate is gone.
	if candidateLookupErrs > 0 {
		logger.WarnCtx(ctx, "dedup unified: candidate book lookup errors",
			"book", book.ID,
			"errors", candidateLookupErrs,
			"total_candidates", len(embeddingCandIDs),
		)
	}

	return nil
}

// upsertCandidateWithLiveLabel upserts a dedup candidate and, only when the
// pair is brand new (never on a score/layer update to an existing pair),
// builds a dataset.BuildExample/dataset.Classify snapshot and records it as a
// labeled example with an auto (rule-based) label_source. This grows the
// dedup tuning dataset continuously as candidates are created, instead of
// only via human review (label_capture.go) or the periodic
// dedup.dataset-backfill op (spec C5).
//
// Live-capture is best-effort: any failure building or persisting the
// snapshot is logged and swallowed — it must never block the primary
// candidate upsert, whose error (if any) is still returned.
func (de *Engine) upsertCandidateWithLiveLabel(ctx context.Context, c database.DedupCandidate) error {
	id, isNew, err := de.upsertCandidateRow(ctx, c)
	if err != nil {
		return err
	}
	if !isNew {
		// Update to an existing pair — never re-label, per the guard in TASK-03/C5.
		return nil
	}
	// Author-pair candidates aren't backed by database.Book rows; BuildExample
	// loads books via GetBook, so live-capture only applies to "book" entities.
	if c.EntityType != "book" || de.bookStore == nil {
		return nil
	}
	c.ID = id
	de.captureLiveLabel(ctx, c)
	return nil
}

// captureLiveLabel builds and persists a Classify snapshot for a
// newly-created candidate pair. Best-effort: any failure is logged at debug
// level and swallowed so it can never affect the caller.
func (de *Engine) captureLiveLabel(ctx context.Context, c database.DedupCandidate) {
	ex, err := dataset.BuildExample(dataset.StoreAdapter{Store: de.bookStore}, c)
	if err != nil {
		slog.Debug("dedup live-capture: build example failed",
			"candidate_id", c.ID, "entity_a", c.EntityAID, "entity_b", c.EntityBID, "err", err)
		return
	}
	// Mirrors dataset_backfill.go: only rule-classified pairs get a Label;
	// unfired pairs are still persisted (unlabeled) so their features are
	// captured for future human/ML labeling.
	if label, reason, fires := dataset.Classify(ex); fires {
		ex.Label = label
		ex.LabelSource = "rule"
		ex.LabelReason = reason
		ex.DecidedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if err := de.upsertLabeledExample(ctx, ex); err != nil {
		slog.Debug("dedup live-capture: upsert labeled example failed",
			"candidate_id", c.ID, "err", err)
	}
}

// canonicalPairIDs returns [aID, bID] in lexicographically sorted order so
// that UpsertCandidate's pair dedup key is stable regardless of call order.
func canonicalPairIDs(a, b string) [2]string {
	if a < b {
		return [2]string{a, b}
	}
	return [2]string{b, a}
}

// isSigForPair reports whether sig.Evidence contains both bookID and candID.
// Used as a simple filter to match a signal emitted by a book-level collector
// (which scans all books) to a specific candidate pair.
func isSigForPair(sig unified.Signal, bookID, candID string) bool {
	return containsStr(sig.Evidence, bookID) && containsStr(sig.Evidence, candID)
}

// isSigForBookID reports whether sig.Evidence contains candBookID.
// Used to filter acoustid signals to a specific candidate book.
func isSigForBookID(evidence, candBookID string) bool {
	return containsStr(evidence, candBookID)
}

// isDurationSigFor checks whether the duration signal evidence mentions
// both bookIDs.
func isDurationSigFor(evidence, bookID, candID string) bool {
	return containsStr(evidence, bookID) && containsStr(evidence, candID)
}

// containsStr reports whether haystack contains needle (substring).
func containsStr(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}

// bestLayerFromSignals returns the most informative layer string for
// DedupCandidate.Layer field, for backward compat with old readers that
// sort/filter by layer name.
//
// Priority: exact_file > exact_acoustid > isbn_asin > metadata_hash >
// lsh_acoustid > embedding_high > metadata_fuzzy > embedding_med > duration
func bestLayerFromSignals(signals []unified.Signal) string {
	priority := map[unified.SignalKind]int{
		unified.SigExactFile:     9,
		unified.SigExactAcoustID: 8,
		unified.SigISBNASIN:      7,
		unified.SigMetaSrcHash:   6,
		unified.SigLSHAcoustID:   5,
		unified.SigEmbedHigh:     4,
		unified.SigMetaFuzzy:     3,
		unified.SigEmbedMedium:   2,
		unified.SigDuration:      1,
	}
	best := ""
	bestP := -1
	for _, s := range signals {
		p, ok := priority[s.Kind]
		if !ok {
			continue
		}
		if p > bestP {
			bestP = p
			best = layerNameForKind(s.Kind)
		}
	}
	if best == "" {
		return "embedding" // safe fallback
	}
	return best
}

// layerNameForKind maps a SignalKind to the legacy DedupCandidate.Layer string
// value.  The layer strings are the values already in use in the candidate
// store; new consumers should use ScoreBreakdown instead.
func layerNameForKind(k unified.SignalKind) string {
	switch k {
	case unified.SigExactFile, unified.SigISBNASIN, unified.SigMetaSrcHash:
		return "exact"
	case unified.SigExactAcoustID, unified.SigLSHAcoustID:
		return "acoustid"
	case unified.SigEmbedHigh, unified.SigEmbedMedium, unified.SigMetaFuzzy:
		return "embedding"
	default:
		return "embedding"
	}
}

// ─── end unified scoring orchestration ──────────────────────────────────────

// checkExactFileHash checks if any other book shares a file hash.
// Auto-merges if hashes match AND same normalized author AND same normalized title.
//
// Every holder of a hash other than this book is considered, not the one book a
// single-answer lookup names. That lookup answers with the live holder with the
// smallest id, so asking it about the OLDEST holder of a hash returns the book
// itself: a check of the older book saw "yourself", found no duplicate, and the
// pair was only ever noticed when the newer book happened to be checked
// (round 4 of #4113). database.BooksHoldingFileHash lists them all, and fails
// closed on a store that cannot.
func (de *Engine) checkExactFileHash(ctx context.Context, book *database.Book, authorName string) (bool, error) {
	// Check book-level file hash
	if book.FileHash != nil && *book.FileHash != "" {
		merged, sawOther, err := de.checkHashHolders(ctx, book, authorName, fileHashMatch{hash: *book.FileHash})
		if err != nil {
			return false, err
		}
		if merged {
			return true, nil
		}
		if sawOther {
			// The book-level path has always ended the check once another
			// book shared the hash and was not merged.
			return false, nil
		}
	}

	// Also check via book files
	files, err := de.bookStore.GetBookFiles(book.ID)
	if err != nil {
		return false, err
	}
	// H1: hash lookup errors here used to be a bare `continue` — a
	// per-file hash lookup failure looked identical to "no match", silently
	// dropping this file out of the exact-file-hash check. Track it and emit
	// one summary Warn for this book so a store-level problem is visible.
	fileHashLookupErrs := 0
	for _, f := range files {
		if f.FileHash == "" {
			continue
		}
		merged, _, err := de.checkHashHolders(ctx, book, authorName, fileHashMatch{hash: f.FileHash, fileID: f.ID})
		if err != nil {
			if errors.Is(err, errHashHolderLookup) {
				fileHashLookupErrs++
				continue
			}
			return false, err
		}
		if merged {
			return true, nil
		}
	}
	if fileHashLookupErrs > 0 {
		slog.Warn("dedup exact-file-hash: file hash lookup errors",
			"book", book.ID, "errors", fileHashLookupErrs, "total_files", len(files))
	}
	return false, nil
}

// errHashHolderLookup marks an error from listing the holders of a hash, as
// opposed to one from acting on a match, so the per-file loop can count lookup
// failures (H1) while still returning a failed merge.
var errHashHolderLookup = errors.New("dedup: list the holders of a file hash")

// checkHashHolders runs handleFileHashMatch against every book other than book
// that holds match.hash, in id order, and stops at the first merge. sawOther
// reports whether any such book existed, merged or not; a trashed holder and a
// member of book's own version group are not counted.
func (de *Engine) checkHashHolders(ctx context.Context, book *database.Book, authorName string, match fileHashMatch) (merged, sawOther bool, err error) {
	holders, err := database.BooksHoldingFileHash(de.bookStore, match.hash)
	if err != nil {
		return false, false, fmt.Errorf("%w: %w", errHashHolderLookup, err)
	}
	for _, other := range holders {
		if other == nil || other.ID == book.ID {
			continue
		}
		// A trashed holder is nothing to act on (a merge winner's soft-deleted
		// loser keeps the winner's hash for 30 days), and a live member of this
		// book's own version group is already merged. Neither is "another book
		// that shares the hash": counting one would end the book-level check
		// and, in checkExactFileHash, skip the per-file lookups of every scan.
		if database.IsInTrash(other) || sameVersionGroup(book, other) {
			continue
		}
		sawOther = true
		merged, err := de.handleFileHashMatch(ctx, book, other, authorName, match)
		if err != nil {
			return false, sawOther, err
		}
		if merged {
			return true, sawOther, nil
		}
	}
	return false, sawOther, nil
}

// sameVersionGroup reports whether a and b are in one (non-empty) version
// group.
func sameVersionGroup(a, b *database.Book) bool {
	return a.VersionGroupID != nil && b.VersionGroupID != nil &&
		*a.VersionGroupID != "" && *a.VersionGroupID == *b.VersionGroupID
}

// handleFileHashMatch decides whether to auto-merge or create a candidate for a file hash match.
// match names the hash the two books share; it is recorded on the candidate
// as the reason the pair exists.
func (de *Engine) handleFileHashMatch(ctx context.Context, book, other *database.Book, authorName string, match fileHashMatch) (bool, error) {
	otherAuthorName := ""
	if other.AuthorID != nil {
		otherAuthor, err := de.bookStore.GetAuthorByID(*other.AuthorID)
		if err == nil && otherAuthor != nil {
			otherAuthorName = otherAuthor.Name
		}
	}

	// The hash lookup does not filter soft-deleted rows (it lists trashed
	// holders too). The book:hash: index it used to
	// read was single-valued and last-writer-wins, so after ANY merge whose
	// winner was not the index owner, the next full scan visited the live
	// winner and the index handed back its own soft-deleted loser. Before
	// this guard that pair was merged again, in the opposite direction:
	// winner soft-deleted into a deleted primary, zero live rows for the
	// title, both hard-deleted by the purge 30 days later (dedup bug hunt
	// F2). A stale owner is not a duplicate; it is nothing to act on.
	if other.MarkedForDeletion != nil && *other.MarkedForDeletion {
		slog.Debug("dedup exact-file-hash: index owner is soft-deleted; skipping",
			"book", book.ID, "owner", other.ID)
		return false, nil
	}
	// Two live members of one version group are already merged.
	if sameVersionGroup(book, other) {
		return false, nil
	}

	sameAuthor := NormalizeAuthorName(authorName) == NormalizeAuthorName(otherAuthorName)
	sameTitle := normalizeTitle(book.Title) == normalizeTitle(other.Title)

	// Two book rows at the same cleaned path (CHAPTER-SUBFOLDER-NN-ROWS,
	// 2026-09-25) are review-queue-only by owner decision, however strong the
	// exact-hash match: route straight to a tagged candidate and never
	// auto-merge, even though this path is otherwise the most confident
	// auto-merge trigger in the engine (identical file content).
	if SamePathPair(book, other) {
		return false, de.upsertExactCandidate(ctx, book, other, "exact", 1.0, fileHashEvidence(book, other, match))
	}

	if sameAuthor && sameTitle && de.AutoMergeEnabled && de.mergeService != nil {
		// Refuse to auto-merge when there is nowhere to write the undo key.
		// This fires unattended on every FullScan Layer-1 pass, so it is the
		// LAST merge that should be irreversible — but a scan-wide abort is
		// worse than not merging one pair, so degrade rather than return an
		// error. Checked here rather than off MergeBooksJournaled's error
		// because that error is indistinguishable from a genuine journal write
		// failure, which IS worth reporting.
		//
		// The two stores degrade differently. The journal and the candidate
		// table both live in embedStore, so with no embedStore there is no
		// candidate row to fall back to either (upsertExactCandidate would
		// dereference the nil store) — drop the pair. With no bookStore the
		// journal cannot record pre-merge snapshot timestamps, but the
		// candidate row still writes, so record the pair for review.
		if de.embedStore == nil {
			slog.Warn("dedup exact-file-hash: auto-merge skipped; undo journal unavailable",
				"book", book.ID, "other", other.ID)
			return false, nil
		}
		if de.bookStore == nil {
			slog.Warn("dedup exact-file-hash: auto-merge skipped; undo journal unavailable, queued for review",
				"book", book.ID, "other", other.ID)
			return false, de.upsertExactCandidate(ctx, book, other, "exact", 1.0, fileHashEvidence(book, other, match))
		}
		// A pair a human pinned for review is never auto-merged, even on an
		// exact file-hash match (automated_guard.go). A lookup error fails
		// closed: the pair is queued, not merged.
		if pinned, perr := de.pairPinnedForReview(book.ID, other.ID); pinned {
			if perr != nil {
				verdictLog.Warn("exact-file-hash auto-merge of %s and %s skipped: manual-candidate lookup failed: %v", book.ID, other.ID, perr)
			}
			return false, de.upsertExactCandidate(ctx, book, other, "exact", 1.0, fileHashEvidence(book, other, match))
		}
		// One shared file is not a shared book: a stray first chapter, or the
		// one file of a many-book row, shares a hash with the whole. Unless the
		// two hold the same audio, a person decides.
		if why := de.sharedFileIsWholeBook(book, other); why != "" {
			verdictLog.Info("exact-file-hash auto-merge of %s and %s queued for review: %s", book.ID, other.ID, why)
			return false, de.upsertExactCandidate(ctx, book, other, "exact", 1.0, fileHashEvidence(book, other, match))
		}
		// MergeBooks serializes its own read-modify-write internally (a mutex
		// on the singleton merge.Service), so two FullScan Layer-1 workers
		// merging into the same "other" book at once are made atomic there —
		// no Engine-level lock needed. The (far more common) non-merge
		// candidate path above/below is unaffected.
		//
		// primaryID is left empty so merge.ElectPrimary decides. This used to
		// force `other` — whichever row happened to own the hash index, i.e.
		// the most recently created — which made every re-import beat the
		// curated original and could keep a file-less row over the one with
		// audio (F1/F3). A stale-pair refusal from MergeBooks is not a scan
		// error: log it and move on.
		//
		// Journaled (DA-02): no candidate row exists for this pair (hence the
		// zero candidate id), and no human saw it before it merged, so the undo
		// ledger is the only way back. The tag is journal provenance, not a
		// book tag — this path applies none.
		//
		// Through ctx, not the exported context.Background wrapper: the
		// merge goes through the run's write gate like every other engine
		// write, and holds both books and their version groups for the
		// whole merge when the run put a book locker on ctx (holdBooks).
		result, _, err := de.mergeBooksJournaled(ctx, 0, []string{book.ID, other.ID}, "", "dedup:merge-source:file-hash-auto")
		if err != nil {
			if _, ok := errors.AsType[*merge.SoftDeletedInputError](err); ok {
				slog.Warn("dedup exact-file-hash: auto-merge skipped a soft-deleted row", "book", book.ID, "other", other.ID, "err", err)
				return false, nil
			}
			return false, fmt.Errorf("auto-merge failed: %w", err)
		}
		slog.Info("dedup auto-merged books (file hash match)", "book", book.ID, "other", other.ID, "primary", result.PrimaryID)
		return true, nil
	}

	// Create candidate even if we don't auto-merge
	return false, de.upsertExactCandidate(ctx, book, other, "exact", 1.0, fileHashEvidence(book, other, match))
}

// checkExactISBN finds all other books with a matching ISBN10, ISBN13, or ASIN
// and emits dedup candidates for each match.
//
// Fast path (when isbn-index-build has run): queries the book:isbn10:,
// book:isbn13:, and book:asin: secondary indexes via GetBookIDsByISBNASIN,
// then loads only the matching books via GetBookByID. O(matches) instead of
// O(N books).
//
// Fallback (index not built or isbnIndexStore not wired): scans all books in
// 500-row batches via GetAllBooks — the original O(N) behavior, always correct.
//
// Both paths apply the same guards: skip self (book.ID == other.ID), skip
// MarkedForDeletion books, and skip books where hasPlausibleAudio is false.
func (de *Engine) checkExactISBN(ctx context.Context, book *database.Book) error {
	bookISBN10 := derefStr(book.ISBN10)
	bookISBN13 := derefStr(book.ISBN13)
	bookASIN := derefStr(book.ASIN)

	if bookISBN10 == "" && bookISBN13 == "" && bookASIN == "" {
		return nil
	}
	if !hasPlausibleAudio(book) {
		return nil // stub / unscanned shell — never anchor an exact-ISBN match
	}

	// Try the indexed fast path first.
	if de.isbnIndexStore != nil && de.isbnIndexStore.IsISBNIndexBuilt() {
		return de.checkExactISBNIndexed(ctx, book, bookISBN10, bookISBN13, bookASIN)
	}

	// Fallback: O(N) GetAllBooks scan (original behavior).
	return de.checkExactISBNScan(ctx, book, bookISBN10, bookISBN13, bookASIN)
}

// checkExactISBNIndexed implements the O(matches) indexed path.
// Only called when the isbn-index-build backfill has completed.
func (de *Engine) checkExactISBNIndexed(ctx context.Context, book *database.Book, bookISBN10, bookISBN13, bookASIN string) error {
	ids, err := de.isbnIndexStore.GetBookIDsByISBNASIN(bookISBN10, bookISBN13, bookASIN)
	if err != nil {
		return fmt.Errorf("isbn index lookup: %w", err)
	}

	for _, otherID := range ids {
		if otherID == book.ID {
			continue
		}
		other, err := de.bookStore.GetBookByID(otherID)
		if err != nil {
			slog.Warn("dedup isbn index: GetBookByID error", "id", otherID, "err", err)
			continue
		}
		if other == nil {
			continue // deleted between index scan and point lookup
		}
		// GetBookByID does not filter MarkedForDeletion; apply the same filter
		// that GetAllBooks applies so indexed and scan paths are equivalent.
		if other.IsSoftDeleted() {
			continue
		}
		if !hasPlausibleAudio(other) {
			continue // stub / unscanned shell on the other side
		}
		if err := de.upsertExactCandidate(ctx, book, other, "exact", 1.0, isbnASINEvidence(book, other)); err != nil {
			slog.Error("dedup upsert ISBN candidate error", "err", err)
		}
	}
	return nil
}

// checkExactISBNScan implements the O(N) fallback path via GetAllBooks.
// Used when the isbn-index-build backfill has not yet run.
func (de *Engine) checkExactISBNScan(ctx context.Context, book *database.Book, bookISBN10, bookISBN13, bookASIN string) error {
	const batchSize = 500
	offset := 0
	for {
		batch, err := de.bookStore.GetAllBooksCore(batchSize, offset)
		if err != nil {
			return fmt.Errorf("get all books at offset %d: %w", offset, err)
		}
		if len(batch) == 0 {
			break
		}

		for i := range batch {
			other := &batch[i]
			if other.ID == book.ID {
				continue
			}
			if !hasPlausibleAudioCore(other) {
				continue // stub / unscanned shell on the other side
			}
			matched := false
			if bookISBN10 != "" && derefStr(other.ISBN10) == bookISBN10 {
				matched = true
			}
			if bookISBN13 != "" && derefStr(other.ISBN13) == bookISBN13 {
				matched = true
			}
			if bookASIN != "" && derefStr(other.ASIN) == bookASIN {
				matched = true
			}
			if matched {
				otherBook := other.ToBook()
				if err := de.upsertExactCandidate(ctx, book, &otherBook, "exact", 1.0, isbnASINEvidence(book, &otherBook)); err != nil {
					slog.Error("dedup upsert ISBN candidate error", "err", err)
				}
			}
		}

		if len(batch) < batchSize {
			break
		}
		offset += batchSize
	}
	return nil
}

// checkExactMetadataSourceHash is the MATCH-1 fast pre-pass: if two books
// share the same metadata_source_hash (sha256 of source:canonical_id) they
// were applied from the exact same external record and are almost certainly
// duplicates. Creates a dedup candidate with similarity 0.99.
//
// Note: intentionally NOT gated by hasPlausibleAudio. A shared
// metadata-source hash is a valid duplicate signal even when one side is an
// unscanned/incomplete file — unlike the title/ISBN emitters, this match is
// anchored to a concrete external record, not just a name collision.
func (de *Engine) checkExactMetadataSourceHash(ctx context.Context, book *database.Book) error {
	if book.MetadataSourceHash == nil || *book.MetadataSourceHash == "" {
		return nil
	}
	others, err := de.bookStore.GetBooksByMetadataSourceHash(*book.MetadataSourceHash)
	if err != nil {
		return fmt.Errorf("get books by metadata source hash: %w", err)
	}
	for i := range others {
		other := &others[i]
		if other.ID == book.ID {
			continue
		}
		if err := de.upsertExactCandidate(ctx, book, other, "metadata_hash", 0.99, metadataHashEvidence(book, other)); err != nil {
			slog.Error("dedup upsert metadata-hash candidate error (book ↔ )", "book", book.ID, "other", other.ID, "err", err)
		}
	}
	return nil
}

// booksFromCore reconstructs []database.Book from the BookCore (memdb-slim)
// projection returned by GetBooksByAuthorIDCore, via the reciprocal
// database.BookCore.ToBook() projection. The nine heavy fields (Description,
// VersionNotes, BookSigV1, BookSigV1Mask, BookSigSegments, BookSigBuiltAt,
// BookSigCoveragePct, Author, Series) are left at their zero value —
// exactly matching what GetBooksByAuthorID already returned before
// STOREFID P3-W2, since memdb never carried them in the first place.
//
// This exists ONLY so checkExactTitle/checkDurationMatch/collectDuration can
// keep passing author-sibling books through the shared, Book-typed helpers
// (hasPlausibleAudio, seriesNumberOf, sameMultiFileBook,
// allNormalizedTitleForms(ForStore), upsertExactCandidate/identifiersConflict
// et al.) unchanged. Those helpers are called from many other sites with
// genuinely full Book values (e.g. GetBookByID results), so widening their
// signatures to accept BookCore would ripple far outside this task's scope.
// None of book/other's heavy fields are read anywhere in these three
// functions or their callees — verified by inspection during STOREFID
// P3-W2 — so this reconstruction is behavior-preserving, not a fidelity
// downgrade.
func booksFromCore(cores []database.BookCore) []database.Book {
	books := make([]database.Book, len(cores))
	for i := range cores {
		books[i] = cores[i].ToBook()
	}
	return books
}

// checkExactTitle checks all books by the same author for near-identical
// titles. Near-identical is defined as Levenshtein distance < 3 on the
// normalized titles, WITH a series-volume safety check: if both books
// carry a distinct series position (either on the Book.SeriesSequence
// field or extracted from the title string), they are rejected even when
// the raw Levenshtein falls under the threshold. Without this guard,
// numbered series volumes like "X 3: A LitRPG Adventure (X, Book 3)" vs
// "X 2: A LitRPG Adventure (X, Book 2)" match at distance 2 and get
// incorrectly flagged as exact duplicates.
//
// Books with empty or near-empty titles are also rejected here — a pair
// of empty strings has a Levenshtein distance of 0 and would otherwise
// match every other empty-titled book by the same author.
//
// Placeholder guard (2026-09-27): a placeholder title ("Unknown Title",
// "read by narrator", ...) or a placeholder author name never pairs here —
// both sides share the author by construction, so a placeholder author means
// the title is the only evidence. See exact_provenance.go for the production
// pairs that motivated it.
func (de *Engine) checkExactTitle(ctx context.Context, book *database.Book, authorName string) error {
	if book.AuthorID == nil {
		return nil
	}
	if !hasUsableTitle(book.Title) {
		return nil
	}
	if titleEvidenceRefusal(book.Title, book.Title, authorName, authorName) != "" {
		return nil
	}
	if !hasPlausibleAudio(book) {
		return nil // stub / unscanned shell — never anchor an exact-title match
	}

	othersCore, err := de.bookStore.GetBooksByAuthorIDCore(*book.AuthorID)
	if err != nil {
		return fmt.Errorf("get books by author: %w", err)
	}
	others := booksFromCore(othersCore)

	bookForms := de.allNormalizedTitleForms(book)
	bookSeriesNum := seriesNumberOf(book)
	for i := range others {
		other := &others[i]
		if other.ID == book.ID {
			continue
		}
		if !hasUsableTitle(other.Title) {
			continue
		}
		if !hasPlausibleAudio(other) {
			continue // stub / unscanned shell on the other side
		}
		// Prevention: never cross-pair the chapters of ONE physical multi-file
		// book (same folder, or shattered across "<prefix> - N" sibling subdirs).
		// This was the 380K-explosion vector. Cheap filepath compare before the
		// O(title-length) Levenshtein, so it also trims per-author O(M²) cost.
		if sameMultiFileBook(book, other) {
			continue
		}
		otherForms := de.allNormalizedTitleForms(other)
		// Closest-form distance: a match exists if ANY form of book is
		// within Levenshtein 2 of ANY form of other. Alt titles let the
		// user encode variants the normalizer can't auto-derive
		// (manga romaji vs English, rebrands, subtitle reorderings).
		dist := minLevenshteinBetweenForms(bookForms, otherForms)
		if dist >= 3 {
			continue
		}
		// Keep the original primary-title pair as the "chosen" form for
		// downstream guards (series-number, digit-diff). Alt-title
		// matching is only for reaching the pair — once we're past the
		// distance threshold we still sanity-check with primary titles.
		normTitle := normalizeTitle(book.Title)
		otherNormTitle := normalizeTitle(other.Title)
		// Series-volume safety (primary): if both books identify as
		// distinct volumes of the same series via structured metadata or
		// an explicit "Book N" / "bk N" / "Vol N" / "#N" marker in the
		// title, reject the pair. Merging volume 3 into volume 2 would
		// silently destroy user content.
		otherSeriesNum := seriesNumberOf(other)
		if bookSeriesNum != "" && otherSeriesNum != "" && bookSeriesNum != otherSeriesNum {
			continue
		}
		// Series-volume safety (fallback): if the normalized titles differ
		// ONLY in digit characters (same non-digit structure, different
		// numbers) the pair is almost certainly two volumes of a series
		// whose volume marker the regex didn't catch. This is the last-
		// ditch guard for title patterns like "Series Name 3" with no
		// explicit "book"/"bk"/"vol" token. False positives here are
		// limited to two books whose titles genuinely differ only in a
		// number — rare enough that dismissing them manually is much
		// cheaper than accidentally merging a wrong volume.
		if titlesDifferOnlyInDigits(normTitle, otherNormTitle) {
			continue
		}
		// Different track/part/volume numbers on both sides ("008-139 ..."
		// vs "128-139 ...") are different fragments or volumes, whatever
		// else the titles share (whole_book_guards.go).
		if titleNumbersConflict(normTitle, otherNormTitle) {
			continue
		}
		// Same author row on both sides (GetBooksByAuthorIDCore), so the
		// author half of the refusal was already checked above.
		if titleEvidenceRefusal(book.Title, other.Title, authorName, authorName) != "" {
			continue
		}
		if err := de.upsertExactCandidate(ctx, book, other, "exact", 1.0, titleAuthorEvidence(book, other, authorName, dist)); err != nil {
			slog.Error("dedup upsert title candidate error", "err", err)
		}
	}
	return nil
}

// durationMatchTolerance is the max percent difference in
// duration (seconds) for two books to be considered duration-
// matches. Two percent catches normal transcoding / chapter
// reshuffling variance while excluding abridged / reorganized
// editions which typically differ by 10%+.
const durationMatchTolerance = 0.02 // 2%

// durationAbridgedThreshold is the minimum percent difference
// for two books with matching title + author to be flagged as
// a likely abridged / unabridged pair rather than a duplicate.
// These aren't emitted as merge candidates — same book content,
// different editions — but BOTH books get a system tag so users
// can filter them for separate handling.
const durationAbridgedThreshold = 0.20 // 20%

// durationLevenshteinMax is the max Levenshtein distance
// between normalized titles for the duration-signal fallback
// to still emit a candidate. This is looser than the
// checkExactTitle threshold (3) because duration match is a
// strong physical-content signal — two files with near-
// identical length and a recognizably similar title are almost
// certainly the same book, even if the title formatting
// differs more than the exact-title check tolerates.
const durationLevenshteinMax = 6

// checkDurationMatch scans books by the same author for duration-
// based similarity signals. A strong duration match (±2%) combined
// with a recognizably similar title is a near-certain duplicate
// indicator — duration is one of the hardest physical signals to
// fake, and normal transcoding variance stays well under 2%.
//
// Emits candidates with layer="exact" when duration matches AND
// titles are within the relaxed Levenshtein threshold. Flags
// obvious abridged/unabridged edition pairs with a system tag on
// BOTH books so the user can filter them manually without merging.
//
// Backlog 1.2. Runs after checkExactTitle so the cheap/strict
// signal fires first; duration is the "I know these are the same
// book but the title encoding differs enough that the strict
// check missed it" fallback.
//
// authorName is the book's resolved author name (the other side shares the
// author row). The placeholder guard is the same as checkExactTitle's: a
// placeholder title or a placeholder author name never pairs here, because
// the title is then the only identity evidence left beside a runtime.
func (de *Engine) checkDurationMatch(ctx context.Context, book *database.Book, authorName string) error {
	if book.AuthorID == nil {
		return nil
	}
	if !hasUsableTitle(book.Title) {
		return nil
	}
	if titleEvidenceRefusal(book.Title, book.Title, authorName, authorName) != "" {
		return nil
	}
	// Canonical runtime, complete only (see knownRuntimeSec). The memo lives
	// for this call only: every book's rows are read at most once here, and
	// never served stale to a later call.
	memo := newBookRuntimeMemo()
	bookDur, known := knownRuntimeSec(de.bookStore, memo, book)
	if !known {
		return nil
	}

	othersCore, err := de.bookStore.GetBooksByAuthorIDCore(*book.AuthorID)
	if err != nil {
		return fmt.Errorf("get books by author: %w", err)
	}
	others := booksFromCore(othersCore)

	// M3: EnsureSingletonBookTag failures below used to be swallowed with
	// `_ =`. These are side-effect tags only (never gate the merge/candidate
	// decision), so behavior stays log-and-continue — just count and warn
	// once per book instead of failing silently.
	tagErrs := 0

	bookNorm := normalizeTitle(book.Title)
	bookForms := de.allNormalizedTitleForms(book)

	for i := range others {
		other := &others[i]
		if other.ID == book.ID {
			continue
		}
		if !hasUsableTitle(other.Title) {
			continue
		}
		if titleEvidenceRefusal(book.Title, other.Title, authorName, authorName) != "" {
			continue
		}
		// Prevention: chapters of ONE multi-file book share near-identical
		// durations and the album-derived title — never emit them as a pair.
		if sameMultiFileBook(book, other) {
			continue
		}

		if !prefilterOtherDuration(bookDur, other, durationAbridgedThreshold) {
			continue
		}

		// Every guard that needs no file read runs BEFORE the runtime read
		// (a Pebble range scan per book). Both actions below require
		// titleDist <= durationLevenshteinMax, so a pair that fails it, or a
		// series/digit guard, can never act and is dropped here.
		//
		// Series-volume guard: same rejection as checkExactTitle.
		// If both books identify as distinct series volumes, don't
		// emit a candidate even when duration matches (a reread of
		// the series often has every volume at the same length).
		bookSeriesNum := seriesNumberOf(book)
		otherSeriesNum := seriesNumberOf(other)
		if bookSeriesNum != "" && otherSeriesNum != "" && bookSeriesNum != otherSeriesNum {
			continue
		}
		otherNorm := normalizeTitle(other.Title)
		if titlesDifferOnlyInDigits(bookNorm, otherNorm) {
			continue
		}
		otherForms := de.allNormalizedTitleForms(other)
		titleDist := minLevenshteinBetweenForms(bookForms, otherForms)
		if titleDist > durationLevenshteinMax {
			continue
		}
		// Whole-book guards (whole_book_guards.go): numbered fragments of one
		// set, and an edit distance that is a large share of a short title.
		if titleNumbersConflict(bookNorm, otherNorm) ||
			titlesDifferByWordSubstitution(bookNorm, otherNorm) {
			continue
		}

		otherDur, otherKnown := knownRuntimeSec(de.bookStore, memo, other)
		if !otherKnown {
			continue
		}
		// Symmetric percent difference so order doesn't matter.
		pct := durationPct(bookDur, otherDur)

		// Short-circuit: completely unrelated durations. 20% is a
		// generous upper bound — anything past that can't be the
		// same book content even in abridged form.
		if pct >= durationAbridgedThreshold {
			continue
		}

		// Exact duration match (±2%) + recognizable title →
		// emit a merge candidate. The relaxed Levenshtein
		// threshold (6 vs 3 in checkExactTitle) is OK here
		// because duration is the strong signal.
		if pct <= durationMatchTolerance && titleDist <= durationLevenshteinMax {
			ev := durationTitleEvidence(book, other, authorName, bookDur, otherDur, pct, titleDist)
			if err := de.upsertExactCandidate(ctx, book, other, "exact", 1.0, ev); err != nil {
				slog.Error("dedup duration candidate upsert error", "err", err)
				continue
			}
			// Tag both sides so users can filter "books the
			// dedup engine matched on duration signal".
			if err := de.ensureSingletonBookTag(ctx,
				de.bookStore, book.ID, "dedup:duration-match", "dedup:duration-match", "system",
			); err != nil {
				tagErrs++
			}
			if err := de.ensureSingletonBookTag(ctx,
				de.bookStore, other.ID, "dedup:duration-match", "dedup:duration-match", "system",
			); err != nil {
				tagErrs++
			}
			continue
		}

		// Duration mismatch 10-20% with same/near-same title is
		// almost always an abridged/unabridged edition pair.
		// Don't emit a merge candidate (they're legitimately
		// different content), but tag both sides so users can
		// filter and handle manually. The threshold starts at
		// 10% because normal transcoding noise ends around 2-5%
		// and 10% is safely above that.
		if pct >= 0.10 && titleDist <= durationLevenshteinMax {
			if err := de.ensureSingletonBookTag(ctx,
				de.bookStore, book.ID, "dedup:duration-abridged", "dedup:duration-abridged", "system",
			); err != nil {
				tagErrs++
			}
			if err := de.ensureSingletonBookTag(ctx,
				de.bookStore, other.ID, "dedup:duration-abridged", "dedup:duration-abridged", "system",
			); err != nil {
				tagErrs++
			}
		}
	}
	if tagErrs > 0 {
		slog.Warn("dedup duration-match: EnsureSingletonBookTag errors",
			"book", book.ID, "errors", tagErrs)
	}
	return nil
}

// hasUsableTitle reports whether a title string is meaningful enough to
// drive dedup decisions. Empty strings, whitespace-only strings, and
// extremely short strings (≤ 2 characters after trimming) are rejected
// — their embeddings collapse into a tiny region of the vector space
// where unrelated records spuriously hit 100% cosine similarity, and
// their Levenshtein distance against any other empty-ish title is 0.
func hasUsableTitle(title string) bool {
	trimmed := strings.TrimSpace(title)
	return len([]rune(trimmed)) > 2
}

// minPlausibleAudioBytes is the smallest file size we treat as a real audio
// file. Anything smaller is a placeholder/stub (a 32-byte .url shortcut, a
// 182-byte broken download) that must never anchor an exact-duplicate match.
const minPlausibleAudioBytes = 256 * 1024 // 256 KiB

// hasPlausibleAudio reports whether a book references real audio content rather
// than a stub or a never-scanned placeholder. A book qualifies if it has a
// positive duration OR a file size at/above the plausible-audio floor. This is
// the engine-side counterpart to the dataset missingFile catcher: it stops the
// exact-title / ISBN emitters from flagging "100% duplicate" when one side is a
// 32-byte stub or an unscanned shell. A large unscanned copy (real size, zero
// duration) still qualifies — it is a genuine duplicate, not garbage.
// isNonPrimaryVersion reports whether b is a non-primary member of a version
// group. Such a book is, by construction, a known duplicate of its group's
// primary — so it must never participate in dedup candidates. Pairing non-primary
// members (with each other or with primaries) re-discovers duplicates the version
// grouping already resolved and balloons the candidate set into the hundreds of
// thousands. See DEDUP-CANDIDATE-EXPLOSION-2026-06-18.
func isNonPrimaryVersion(b *database.Book) bool {
	return b != nil && b.IsPrimaryVersion != nil && !*b.IsPrimaryVersion
}

// isNonPrimaryVersionCore is the BookCore-typed twin of isNonPrimaryVersion
// (IsPrimaryVersion is a Core-safe field).
func isNonPrimaryVersionCore(b *database.BookCore) bool {
	return b != nil && b.IsPrimaryVersion != nil && !*b.IsPrimaryVersion
}

// upsertExactCandidate writes one exact-family dedup candidate (layer
// "exact"/"metadata_hash"), skipping any pair where either side is a non-primary
// version-group member. ALL exact emitters route through here so the primary gate
// lives in exactly one place — a future emitter cannot reintroduce the balloon
// without going through this guard. Returns the store error so callers that
// propagate it keep their contract.
//
// ev names the rule that fired and what it matched. It is stored on the row
// as a provenance-only breakdown (ExactRuleBreakdown) so the review panel can
// say why the pair exists; a call without a rule is a programming error and
// is refused rather than written unexplained.
func (de *Engine) upsertExactCandidate(ctx context.Context, a, b *database.Book, layer string, sim float64, ev exactEvidence) error {
	if ev.rule == "" {
		return fmt.Errorf("dedup: exact candidate %s/%s (layer %s) emitted without a rule", a.ID, b.ID, layer)
	}
	if isNonPrimaryVersion(a) || isNonPrimaryVersion(b) {
		return nil
	}
	// A book in the trash or already merged into another is not a book to
	// pair: the pair can only be acted on through the book it was merged
	// into, which its own checks reach. Before this gate a merged-away loser
	// kept producing pending pairs (2026-12-20, "The Long Way Home").
	if a.IsRetired() || b.IsRetired() {
		return nil
	}
	if identifiersRuleOut(a, b) {
		slog.Debug("dedup exact candidate dropped by identifier gate",
			"book_a", a.ID, "book_b", b.ID, "layer", layer)
		return nil
	}
	if isBoilerplateTitle(a.Title) || isBoilerplateTitle(b.Title) {
		slog.Debug("dedup exact candidate dropped by boilerplate-title gate",
			"book_a", a.ID, "book_b", b.ID, "layer", layer)
		return nil
	}
	// Both runtime gates below read each book's file rows; one memo for this
	// call makes that one read per book. Call-scoped on purpose: a memo that
	// outlived the call could serve a runtime whose rows changed without the
	// book's UpdatedAt moving (a missing flag flipping, a row added with no
	// duration — RecomputeBookAggregates only writes when a sum changes).
	memo := newBookRuntimeMemo()
	if de.hasKnownShortDurationMemo(memo, a) || de.hasKnownShortDurationMemo(memo, b) {
		slog.Debug("dedup exact candidate dropped by min-duration gate",
			"book_a", a.ID, "book_b", b.ID, "layer", layer)
		return nil
	}
	if de.isPartVsWholeMismatchMemo(memo, a, b) {
		slog.Debug("dedup exact candidate dropped by part-vs-whole gate",
			"book_a", a.ID, "book_b", b.ID, "layer", layer)
		return nil
	}
	if titleOnlyRule(ev.rule) && de.fragmentPairMemo(memo, a, b) {
		logger.DebugCtx(ctx, "dedup exact candidate dropped by fragment gate",
			"book_a", a.ID, "book_b", b.ID, "layer", layer, "rule", ev.rule)
		return nil
	}
	if runtimeGapRule(ev.rule) {
		refuse, note := de.runtimeGapMemo(memo, a, b)
		if refuse {
			logger.DebugCtx(ctx, "dedup exact candidate dropped by runtime-gap gate",
				"book_a", a.ID, "book_b", b.ID, "layer", layer, "rule", ev.rule)
			return nil
		}
		ev.detail += note
	}
	// NOTE: an AcoustID-signature emission veto was intentionally NOT wired here.
	// A prod dry-run (of the since-removed ReevaluateAcoustIDConflicts
	// diagnostic) showed it is not viable as a gate: 65% of candidate books have no AcoustID
	// fingerprint (unjudgeable), and BookSignatureSimilarityMasked returns ~0.50 for UNCORRELATED audio (the
	// noise floor: uncorrelated chromaprints differ in ~half their bits). So there
	// is no defensible similarity threshold that separates dups from non-dups on
	// this data. A future veto needs measured dup-vs-nondup separation (and
	// fingerprint coverage) first; the unused helper was removed in 01-P73.
	cand := database.DedupCandidate{
		EntityType: "book",
		EntityAID:  a.ID,
		EntityBID:  b.ID,
		Layer:      layer,
		Similarity: &sim,
		Status:     "pending",
		// The rule signal, plus the non-scoring SigSamePath tag for
		// same-cleaned-path pairs (CHAPTER-SUBFOLDER-NN-ROWS, 2026-09-25) so
		// the review UI can also explain why no automated pass will resolve
		// the pair — see SamePathPair.
		ScoreBreakdown: exactBreakdownFor(a, b, ev),
	}
	return de.upsertCandidateWithLiveLabel(ctx, cand)
}

// identifiersConflict reports whether a and b have a definitive, both-present
// identifier mismatch. Missing identifiers are conservative and never conflict.
func identifiersConflict(a, b *database.Book) bool {
	if a == nil || b == nil {
		return false
	}
	return normalizedIDConflict(a.ISBN13, b.ISBN13, normalizeISBN) ||
		normalizedIDConflict(a.ISBN10, b.ISBN10, normalizeISBN) ||
		normalizedIDConflict(a.ASIN, b.ASIN, normalizeASIN)
}

// identifiersRuleOut reports whether a and b are different books by their identifiers,
// for deciding if a pair is worth showing to a person. One Audible number is one
// recording, whatever the ISBNs say: metadata sources give a recording its own ISBN or
// the hardcover's. Titles naming different volumes are the exception, there the number
// was matched to the wrong volume. Merging without a person asks for more, see
// identifiersConflict.
func identifiersRuleOut(a, b *database.Book) bool {
	if a != nil && b != nil && a.ASIN != nil && b.ASIN != nil {
		if asin := normalizeASIN(*a.ASIN); asin != "" && asin == normalizeASIN(*b.ASIN) &&
			!titleVolumesConflict(a.Title, b.Title) {
			return false
		}
	}
	return identifiersConflict(a, b)
}

func normalizedIDConflict(a, b *string, normalize func(string) string) bool {
	if a == nil || b == nil {
		return false
	}
	normalizedA := normalize(*a)
	normalizedB := normalize(*b)
	return normalizedA != "" && normalizedB != "" && normalizedA != normalizedB
}

func normalizeISBN(v string) string {
	s := strings.ReplaceAll(strings.TrimSpace(v), "-", "")
	return strings.ReplaceAll(s, " ", "")
}

func normalizeASIN(v string) string {
	return strings.ToUpper(strings.TrimSpace(v))
}

// hasKnownShortDurationMemo reports whether book has a known, COMPLETE
// canonical runtime (knownRuntimeSec) strictly under
// minFingerprintMatchSeconds, reading file rows through memo (nil: no memo).
// Unknown runtimes are conservative and never treated as "short" — matches the
// hasPlausibleAudio convention of not disqualifying on missing data. A PARTIAL
// runtime is unknown too: it used to read Book.Duration, so a multi-file book
// with one probed 45-second intro file was "short" and every exact candidate
// for it was dropped — and drain_stale deleted the ones already stored.
func (de *Engine) hasKnownShortDurationMemo(memo *bookRuntimeMemo, book *database.Book) bool {
	if book == nil {
		return false
	}
	rt, _, _ := runtimeAndRows(de.bookStore, memo, book)
	return shortRuntime(rt)
}

// isPartVsWholeMismatchMemo reports whether a and b look like a single-file
// part being compared against a multi-file whole — e.g. one side has exactly
// one BookFile whose total duration is a small fraction of the other side's
// total duration. Such pairs must not be emitted as 100%-confidence exact
// duplicates even if titles/identifiers otherwise match, since a mis-tagged
// chapter file is common and an incorrect merge is destructive.
//
// Unknown or zero durations/file counts are conservative and never trigger
// the guard — this only fires when both sides' file counts and durations are
// known and clearly mismatched, mirroring hasPlausibleAudio's convention.
// File rows are read through memo (nil: no memo).
func (de *Engine) isPartVsWholeMismatchMemo(memo *bookRuntimeMemo, a, b *database.Book) bool {
	if a == nil || b == nil || de.bookStore == nil {
		return false
	}
	if memo == nil {
		memo = newBookRuntimeMemo()
	}
	rtA, rowsA, okA := runtimeAndRows(de.bookStore, memo, a)
	if !okA || rowsA == 0 {
		return false
	}
	rtB, rowsB, okB := runtimeAndRows(de.bookStore, memo, b)
	if !okB || rowsB == 0 {
		return false
	}
	if !partVsWholeRuntime(rtA, rowsA, rtB, rowsB) {
		return false
	}
	// The "part" is not a part when one of the whole's files is byte-for-byte
	// the part's file: the whole then holds the same book more than once
	// (2026-12-20, "The Crafting of Chess": an m4b and an mp3 of the book,
	// each kept twice, read 4x the runtime of the one-file copy beside it).
	if sharesContentHash(contentHashesMemo(de.bookStore, memo, a), contentHashesMemo(de.bookStore, memo, b)) {
		return false
	}
	return true
}

// fragmentPairMemo reports whether either side's canonical runtime is a
// fragment's (fragmentRuntime).
func (de *Engine) fragmentPairMemo(memo *bookRuntimeMemo, a, b *database.Book) bool {
	if de.bookStore == nil {
		return false
	}
	rtA, _, _ := runtimeAndRows(de.bookStore, memo, a)
	rtB, _, _ := runtimeAndRows(de.bookStore, memo, b)
	return fragmentRuntime(rtA) || fragmentRuntime(rtB)
}

// runtimeGapMemo is runtimeGap on a and b's canonical runtimes. A failed
// file-row read on either side judges nothing.
func (de *Engine) runtimeGapMemo(memo *bookRuntimeMemo, a, b *database.Book) (bool, string) {
	if de.bookStore == nil {
		return false, ""
	}
	rtA, _, okA := runtimeAndRows(de.bookStore, memo, a)
	rtB, _, okB := runtimeAndRows(de.bookStore, memo, b)
	if !okA || !okB {
		return false, ""
	}
	return runtimeGap(rtA, rtB)
}

func hasPlausibleAudio(book *database.Book) bool {
	if book == nil {
		return false
	}
	if book.Duration != nil && *book.Duration > 0 {
		return true
	}
	if book.FileSize != nil && *book.FileSize >= minPlausibleAudioBytes {
		return true
	}
	return false
}

// hasPlausibleAudioCore is the BookCore-typed twin of hasPlausibleAudio, used
// by call sites reading from GetAllBooksCore (Duration/FileSize are both
// Core-safe fields, so no stripped-field risk here).
func hasPlausibleAudioCore(book *database.BookCore) bool {
	if book == nil {
		return false
	}
	if book.Duration != nil && *book.Duration > 0 {
		return true
	}
	if book.FileSize != nil && *book.FileSize >= minPlausibleAudioBytes {
		return true
	}
	return false
}

// seriesNumberOf returns a stable string representation of a book's
// series position, if one can be determined. It prefers the structured
// Book.SeriesSequence field; if that's unset it falls back to extracting
// a trailing book-number token from the title (handling patterns like
// "Title 3", "Title, Book 3", "Title (Book 3)", "Title #3"). Returns ""
// if no position can be determined.
func seriesNumberOf(book *database.Book) string {
	if book.SeriesSequence != nil {
		return strconv.Itoa(*book.SeriesSequence)
	}
	return extractSeriesNumberFromTitle(book.Title)
}

// seriesNumberOfCore is the BookCore-typed twin of seriesNumberOf (both
// SeriesSequence and Title are Core-safe fields).
func seriesNumberOfCore(book *database.BookCore) string {
	if book.SeriesSequence != nil {
		return strconv.Itoa(*book.SeriesSequence)
	}
	return extractSeriesNumberFromTitle(book.Title)
}

// seriesNumberInTitleRe matches an explicit book-volume marker followed by
// a number. Recognized markers (case-insensitive, optional trailing dot):
//
//	book, bk, volume, vol, number, no, part, pt, episode, ep, #
//
// Examples that match: "Reclaiming Honor bk 6", "Title, Book 3",
// "Title Vol. 12", "Title #4", "Title Ep 7", "title bk.3" (no space).
// The capture group is the digit portion only.
var seriesNumberInTitleRe = regexp.MustCompile(
	`(?i)(?:book|bk|volume|vol|number|no|part|pt|episode|ep|#)\.?\s*(\d+(?:\.\d+)?)`,
)

// extractSeriesNumberFromTitle looks for an explicit volume marker token
// anywhere in the title and returns the matched number as a string.
// Returns "" if none found. It only matches explicit book-volume markers —
// a bare number in a title ("1984") is not treated as a series position.
//
// This is the safety net that stops Layer 1 from merging "Reclaiming
// Honor bk 6" into "Reclaiming Honor bk 7" just because the normalized
// titles differ by two characters and slip under the Levenshtein
// threshold.
func extractSeriesNumberFromTitle(title string) string {
	m := seriesNumberInTitleRe.FindStringSubmatch(title)
	if len(m) >= 2 {
		return m[1]
	}
	return ""
}

// titlesDifferOnlyInDigits reports whether two titles have identical
// structure after stripping all digit characters. When true, the two
// titles are near-certainly two volumes of a series where the volume
// marker token isn't one the regex recognizes — e.g. "Title 3" vs
// "Title 4", "Series Name Six" vs "Series Name Seven" (no, that one
// has letter differences and returns false), "Reclaiming Honor abc6"
// vs "Reclaiming Honor abc7".
//
// The function is intentionally strict: both titles must match exactly
// after digit removal AND at least one digit must be present in each.
// This avoids false rejections for unrelated books with matching
// non-digit content (e.g. two books titled "Untitled" — no digits, so
// the function returns false and the pair is allowed through).
//
// A Chinese, Japanese or Korean volume mark counts as digits
// (wideVolumesConflict).
func titlesDifferOnlyInDigits(a, b string) bool {
	if wideVolumesConflict(a, b) {
		return true
	}
	// Normalize: replace each digit with a space, then collapse runs of
	// whitespace, then trim. Replacing (rather than dropping) digits
	// avoids "title12" and "title" producing different strippeds when
	// one is "title12sub" and the other is "title sub" — both collapse
	// to "title sub" the right way. Collapsing whitespace handles
	// "title 2" -> "title " -> "title" vs plain "title".
	normalize := func(s string) string {
		var sb strings.Builder
		for _, r := range s {
			if r >= '0' && r <= '9' {
				sb.WriteRune(' ')
				continue
			}
			sb.WriteRune(r)
		}
		return strings.Join(strings.Fields(sb.String()), " ")
	}
	normA := normalize(a)
	normB := normalize(b)
	if normA != normB {
		return false
	}
	// Non-digit content is identical (ignoring whitespace differences
	// where digits used to be). For this to count as a series-volume
	// diff, the digit strings must differ. If both digit strings are
	// identical, it's the same title (e.g. both "Foundation 1" — same
	// book, not a series difference). If one side has no digits and the
	// other has a digit, that's a "Backyard Dungeon" vs "Backyard Dungeon
	// 2" pattern where the first book is volume 1 and the second is
	// volume 2 — a real series-volume diff.
	digitsA := extractDigits(a)
	digitsB := extractDigits(b)
	if digitsA == digitsB {
		return false
	}
	// At least one side must have a digit; otherwise both digit strings
	// are "" and the == check above would have caught it.
	return true
}

// extractDigits returns all digit characters from s concatenated in
// order. "Book 3 part 2" → "32".
func extractDigits(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// findSimilarBooks runs Layer 2 embedding similarity search for a book.
func (de *Engine) findSimilarBooks(ctx context.Context, bookID string) error {
	emb, err := de.embedStore.Get("book", bookID)
	if err != nil || emb == nil {
		return fmt.Errorf("no embedding for book %s", bookID)
	}

	// Load the query book once so we can consult its version_group_id, its
	// title, and its series position when filtering candidates. If the
	// lookup fails we proceed without the filter — skipping pairs is an
	// optimisation, not a correctness need, but a nil queryBook means we
	// must skip the version-group and series-volume checks below.
	queryBook, _ := de.bookStore.GetBookByID(bookID)

	// Guard against embeddings that should never have been created in the
	// first place. If the query book has an empty/near-empty title, its
	// embedding is noise and everything it matches will be garbage —
	// treat this as a no-op rather than creating candidates.
	if queryBook != nil && !hasUsableTitle(queryBook.Title) {
		return nil
	}
	// A placeholder title embeds as the placeholder, so every placeholder
	// book is every other one's nearest neighbour (2026-09-27, see
	// exact_provenance.go). Same guard as the exact title rules.
	queryAuthor := de.authorNameFor(queryBook)
	if queryBook != nil && titleEvidenceRefusal(queryBook.Title, queryBook.Title, "", "") != "" {
		return nil
	}

	querySeriesNum := ""
	if queryBook != nil {
		querySeriesNum = seriesNumberOf(queryBook)
	}

	// DEDUP-2/3: resolve the active embedding model's low threshold (the
	// candidate-emission floor). Falls back to de.BookLowThreshold for any model
	// without a per-model override — byte-for-byte unchanged.
	_, bookLow := de.resolvedBookThresholds()

	var results []database.SimilarityResult
	if de.chromemStore != nil {
		filter := map[string]string{"is_primary_version": "true"}
		chromemResults, cErr := de.chromemStore.FindSimilar(ctx, "book", emb.Vector, 20, filter)
		if cErr != nil {
			return cErr
		}
		for _, cr := range chromemResults {
			if cr.Similarity >= float32(bookLow) {
				results = append(results, database.SimilarityResult{
					EntityID:   cr.EntityID,
					Similarity: cr.Similarity,
				})
			}
		}
	}
	// SQLite linear-scan fallback. Hit when chromem isn't wired at all,
	// OR when chromem is wired but empty (the DEDUP_CHROMEM_LAZY=true
	// path skips the eager HydrateChromem at startup to save ~6GB heap).
	// SQLite full-scan + cosine is ~50-200ms per query for 42K books vs
	// chromem's <10ms; dedup queries are rare so the tradeoff is fine.
	if len(results) == 0 && de.embedStore != nil {
		fallback, fErr := de.embedStore.FindSimilar("book", emb.Vector, float32(bookLow), 20)
		if fErr != nil {
			return fErr
		}
		results = fallback
	}

	for _, r := range results {
		if r.EntityID == bookID {
			continue
		}
		otherBook, _ := de.bookStore.GetBookByID(r.EntityID)
		if otherBook == nil {
			// Other book no longer exists — skip the candidate.
			continue
		}
		// Drop candidates where the OTHER side is a non-primary version-group
		// member. Non-primary books are now embedded (calibration/QA
		// datapoint — see DEDUP-NONPRIMARY-EMBED-KEEP-2026-07), so the SQLite
		// linear-scan fallback above can surface one as a similarity match
		// even though the chromem ANN path already excludes them via its
		// is_primary_version filter. Candidate generation stays primary-only
		// on both sides regardless of which path found the match.
		if isNonPrimaryVersion(otherBook) {
			continue
		}
		// Drop candidates with no usable title on the other side. Their
		// embedding is noise (same reason as the query-side guard above).
		if !hasUsableTitle(otherBook.Title) {
			continue
		}
		if queryBook != nil && titleEvidenceRefusal(queryBook.Title, otherBook.Title, queryAuthor, de.authorNameFor(otherBook)) != "" {
			continue
		}
		// Drop candidates that are already siblings in the same version
		// group. The version-group system already knows these are the same
		// logical book in different formats, so surfacing them as dedup
		// candidates is just noise.
		if queryBook != nil && queryBook.VersionGroupID != nil && *queryBook.VersionGroupID != "" &&
			otherBook.VersionGroupID != nil &&
			*otherBook.VersionGroupID == *queryBook.VersionGroupID {
			continue
		}
		// Drop candidates that are distinct volumes of a numbered series.
		// Embeddings cannot distinguish "Book 3" from "Book 4" well because
		// the titles are 99% identical — we have to filter these out by
		// structured metadata. The explicit marker check is the primary
		// signal (Book.SeriesSequence or a "bk"/"book"/"vol"/"#" token in
		// the title); the digit-structure check is the fallback for titles
		// like "Series Name 3" that have no explicit marker.
		if querySeriesNum != "" {
			if otherSeriesNum := seriesNumberOf(otherBook); otherSeriesNum != "" && otherSeriesNum != querySeriesNum {
				continue
			}
		}
		if queryBook != nil && titlesDifferOnlyInDigits(normalizeTitle(queryBook.Title), normalizeTitle(otherBook.Title)) {
			continue
		}
		// Drop candidates where both books share the same parent directory.
		// Multi-file audiobooks split into chapters (011.mp3, 062.mp3, …)
		// stored in the same folder produce identical text embeddings, causing
		// 100% similarity scores between sibling chapter-books that are clearly
		// not duplicates of each other.
		if queryBook != nil && queryBook.FilePath != "" && otherBook.FilePath != "" &&
			filepath.Dir(queryBook.FilePath) == filepath.Dir(otherBook.FilePath) {
			continue
		}
		sim := float64(r.Similarity)
		if err := de.upsertCandidateWithLiveLabel(ctx, database.DedupCandidate{
			EntityType: "book",
			EntityAID:  bookID,
			EntityBID:  r.EntityID,
			Layer:      "embedding",
			Similarity: &sim,
			Status:     "pending",
		}); err != nil {
			logger.ErrorCtx(ctx, "dedup upsert embedding candidate error", "err", err)
		}
	}
	return nil
}

// CheckAuthor runs Layer 2 embedding similarity for an author.
func (de *Engine) CheckAuthor(ctx context.Context, authorID int) error {
	author, err := de.bookStore.GetAuthorByID(authorID)
	if err != nil {
		return fmt.Errorf("get author %d: %w", authorID, err)
	}
	if author == nil {
		return fmt.Errorf("author %d not found", authorID)
	}

	if de.embedClient != nil {
		if err := de.EmbedAuthor(ctx, authorID); err != nil {
			return fmt.Errorf("embed author: %w", err)
		}
	}

	entityID := strconv.Itoa(authorID)
	emb, err := de.embedStore.Get("author", entityID)
	if err != nil || emb == nil {
		return nil // no embedding, nothing to compare
	}

	var results []database.SimilarityResult
	if de.chromemStore != nil {
		chromemResults, cErr := de.chromemStore.FindSimilar(ctx, "author", emb.Vector, 20, nil)
		if cErr != nil {
			return cErr
		}
		for _, cr := range chromemResults {
			if cr.Similarity >= float32(de.AuthorLowThreshold) {
				results = append(results, database.SimilarityResult{EntityID: cr.EntityID, Similarity: cr.Similarity})
			}
		}
	}
	// SQLite linear-scan fallback. Hit when chromem isn't wired, or when
	// chromem is wired-but-empty under DEDUP_CHROMEM_LAZY=true. See the
	// matching block in CheckBook above for the tradeoff rationale.
	if len(results) == 0 && de.embedStore != nil {
		fallback, fErr := de.embedStore.FindSimilar("author", emb.Vector, float32(de.AuthorLowThreshold), 20)
		if fErr != nil {
			return fErr
		}
		results = fallback
	}

	for _, r := range results {
		if r.EntityID == entityID {
			continue
		}
		sim := float64(r.Similarity)
		if err := de.upsertCandidateWithLiveLabel(ctx, database.DedupCandidate{
			EntityType: "author",
			EntityAID:  entityID,
			EntityBID:  r.EntityID,
			Layer:      "embedding",
			Similarity: &sim,
			Status:     "pending",
		}); err != nil {
			logger.ErrorCtx(ctx, "dedup upsert author candidate error", "err", err)
		}
	}
	return nil
}

// EmbedStatus classifies the outcome of a single EmbedBook call so callers
// can count live API usage separately from no-op traversals. The log line
// in runEmbeddingBackfill used to say "N books embedded" for every
// successful return regardless of what actually happened, which made the
// backfill's real cost invisible. With this enum a caller can report:
//
//	Embedded N (cached M, skipped_non_primary P, skipped_empty_title Q)
//
// making it obvious at a glance whether a run actually called the
// embeddings API or just walked the library to validate state.
type EmbedStatus int

const (
	// EmbedStatusEmbedded means the embeddings API was called and the
	// resulting vector was written to the store. This is the only status
	// that costs money.
	EmbedStatusEmbedded EmbedStatus = iota

	// EmbedStatusCached means the book already had an embedding whose
	// text_hash matched the current title/author/narrator, so no API
	// call was made and no row was written. On re-runs of an unchanged
	// library almost every book lands here.
	EmbedStatusCached

	// EmbedStatusSkippedNonPrimary is retained for backward compatibility
	// with callers that switch on it (e.g. internal/server/embedding_backfill.go)
	// but is no longer produced by prepBookEmbed/EmbedBook: non-primary
	// version-group members now get a real embedding like any other book (kept
	// as a calibration/QA datapoint), they just don't feed findSimilarBooks.
	// See DEDUP-NONPRIMARY-EMBED-KEEP-2026-07.
	EmbedStatusSkippedNonPrimary

	// EmbedStatusSkippedEmptyTitle means the book has no usable title
	// (empty, whitespace-only, or ≤ 2 characters after trimming).
	// Embedding such a book would collapse into a dense cluster where
	// unrelated records spuriously match at ~100% cosine. Any stale row
	// for the book is deleted on the way out.
	EmbedStatusSkippedEmptyTitle
)

// String returns a short human-readable form of the status, suitable for
// log output.
func (s EmbedStatus) String() string {
	switch s {
	case EmbedStatusEmbedded:
		return "embedded"
	case EmbedStatusCached:
		return "cached"
	case EmbedStatusSkippedNonPrimary:
		return "skipped_non_primary"
	case EmbedStatusSkippedEmptyTitle:
		return "skipped_empty_title"
	default:
		return "unknown"
	}
}

// EmbedBook generates and stores an embedding for the given book.
// Returns a status classifying what actually happened so callers can
// distinguish live API calls from cache hits and skipped-by-policy books.
//
// Non-primary versions (members of a version group that are not the primary
// representative) are embedded exactly like any other book — the embedding
// is retained as a calibration/QA datapoint even though the book itself will
// never seed a new dedup candidate (see isNonPrimaryVersion gates around
// findSimilarBooks in CheckBook/FullScan). Empty-title books are still
// skipped, with any stale row for them deleted on the way out.
func (de *Engine) EmbedBook(ctx context.Context, bookID string) (EmbedStatus, error) {
	results, err := de.EmbedBooks(ctx, []string{bookID})
	if err != nil {
		return 0, err
	}
	return results[bookID], nil
}

// EmbeddingModel returns the model name the wired embedding client is pinned
// to (e.g. "text-embedding-3-large" or "bge-m3"), or "" if no client is
// configured or the engine is nil. This is the authoritative target model for the re-embed op:
// vectors Upserted by EmbedBooks are tagged with exactly this value, so the
// op can skip books already stored at this model (resumable re-embed).
func (de *Engine) EmbeddingModel() string {
	if de == nil || de.embedClient == nil {
		return ""
	}
	return de.embedClient.Model()
}

// EmbedConcurrency is how many EmbedBook calls a fan-out should keep in
// flight: the router's capacity for the pinned embedding model, or fallback
// when that is 0 or no client is wired. A fixed size equal to one endpoint's
// slots would leave every other embed host idle.
func (de *Engine) EmbedConcurrency(fallback int) int {
	if de.embedClient == nil {
		return fallback
	}
	if n := de.embedClient.Capacity(); n > 0 {
		return n
	}
	return fallback
}

// EmbedReadiness is nil when a synchronous embed fan-out can start: some
// endpoint serves the pinned embedding model now (or no client is wired).
// Otherwise it is the router's refusal (each endpoint and why, errors.Is
// ai.ErrNoCapableEndpoint), so the op can fail once at start.
func (de *Engine) EmbedReadiness() error {
	if de.embedClient == nil {
		return nil // nothing to fan out; the embed paths refuse on their own
	}
	return de.embedClient.Readiness()
}

// resolvedBookThresholds returns the active book high/low cosine thresholds for
// the wired embedding client's model (DEDUP-2/3).
//
// It diverges from the engine's BookHighThreshold/BookLowThreshold fields ONLY
// when the active model has an explicit calibrated entry in
// config.AppConfig.Dedup.EmbeddingThresholdsByModel. For any model without such
// an entry — including the legacy OpenAI model and every not-yet-calibrated
// model — and when no embedding client is wired (the test-injection path), it
// returns the engine's field values unchanged, guaranteeing byte-for-byte
// behaviour and preserving the direct-field-set test seam.
func (de *Engine) resolvedBookThresholds() (high, low float64) {
	high, low = de.BookHighThreshold, de.BookLowThreshold
	if de.embedClient == nil {
		return high, low
	}
	model := de.embedClient.Model()
	if _, ok := config.AppConfig.Dedup.EmbeddingThresholdsByModel[model]; ok {
		return config.AppConfig.Dedup.ThresholdsForModel(model)
	}
	return high, low
}

// prepBookEmbed runs the per-book skip-checks and builds the embedding text +
// hash. Returns terminal=true when a final EmbedStatus has been determined
// (skip cases or pre-existing cache hit by hash) so the caller can record the
// result without further work; terminal=false means the book needs a fresh
// embed and (text, hash) are valid.
//
// Extracted from the old EmbedBook so the per-book prep is shared between
// EmbedBook (single) and EmbedBooks (batched). The mirror-to-chromem call on
// the cached path happens here because it's free regardless of which caller
// invoked us.
func (de *Engine) prepBookEmbed(ctx context.Context, bookID string) (
	book *database.Book, text string, hash string, status EmbedStatus, terminal bool, err error,
) {
	book, err = de.bookStore.GetBookByID(bookID)
	if err != nil {
		return nil, "", "", 0, true, fmt.Errorf("get book %s: %w", bookID, err)
	}
	if book == nil {
		return nil, "", "", 0, true, fmt.Errorf("book %s not found", bookID)
	}

	// Non-primary version-group members used to be skipped entirely (and
	// their stale row deleted) because embeddings were OpenAI-billed and
	// candidate generation is primary-only anyway. Embeddings are now local
	// and free (Ollama), and skipping them entirely meant any dedup-candidate
	// or gold-label pair referencing a non-primary book could never be
	// scored during calibration (dedup.calibrate-embedding-thresholds counts
	// it as skipped_missing since EmbeddingStore.Get returns nil). Non-primary
	// books now flow through the same embed path as primary books — the
	// embedding is retained as a calibration/QA datapoint. Candidate
	// generation itself stays primary-only: see isNonPrimaryVersion gates at
	// the findSimilarBooks call sites in CheckBook and FullScan.

	if !hasUsableTitle(book.Title) {
		if delErr := de.deleteEmbedding(ctx, "book", bookID); delErr != nil {
			logger.InfoCtx(ctx, "dedup delete stale embedding for empty-title", "bookID", bookID, "delErr", delErr)
		}
		de.deleteBookFromChromem(ctx, bookID)
		return book, "", "", EmbedStatusSkippedEmptyTitle, true, nil
	}

	authorName := ""
	if book.AuthorID != nil {
		if author, lookupErr := de.bookStore.GetAuthorByID(*book.AuthorID); lookupErr == nil && author != nil {
			authorName = author.Name
		}
	}
	seriesName := ""
	if book.SeriesID != nil {
		if series, lookupErr := de.bookStore.GetSeriesByID(*book.SeriesID); lookupErr == nil && series != nil {
			seriesName = series.Name
		}
	}
	seriesSeq := seriesNumberOf(book)

	text = aitypes.BuildBookEmbeddingText(book.Title, authorName, derefStr(book.Narrator), seriesName, seriesSeq)
	hash = aitypes.TextHash(text)

	existing, getErr := de.embedStore.Get("book", bookID)
	if getErr == nil && existing != nil && existing.TextHash == hash && de.embeddingModelMatches(existing.Model) {
		de.mirrorCachedBook(ctx, book, *existing)
		return book, text, hash, EmbedStatusCached, true, nil
	}
	return book, text, hash, 0, false, nil
}

// embeddingModelMatches reports whether a stored embedding's model matches the
// currently-wired embedding client's model. A mismatch — e.g. after switching
// the embedding backend from OpenAI (text-embedding-3-large, 3072-dim) to a
// local model (bge-m3, 1024-dim) — must FORCE a re-embed even when the text
// hash is unchanged. Without this, prepBookEmbed skips every book on a
// content-hash hit and a model cutover silently no-ops, leaving stale vectors
// of the wrong dimension (which then score 0 against the new model's vectors).
// Empty stored model (pre-model-tagging rows) counts as a mismatch so those are
// re-embedded too.
func (de *Engine) embeddingModelMatches(storedModel string) bool {
	if de.embedClient == nil {
		return true // no client to compare against; don't force churn
	}
	return storedModel == de.embedClient.Model()
}

// EmbedBooks generates embeddings for the given book IDs in a single API call
// per chunk, instead of one call per book. Returns a status map keyed by book
// ID describing what happened (Embedded / Cached / SkippedNonPrimary /
// SkippedEmptyTitle). Per-book errors are logged and the book is omitted from
// the result map; the call only returns an error for whole-batch failures
// (API call, missing client).
//
// Why batch: text-embedding-3-large bills per request and per token. Calling
// it once with N inputs costs roughly the same as calling it once with 1
// input — token volume dominates, request overhead does not. Sending books
// one at a time across a 10K-book FullScan therefore wasted ~10K request
// round-trips and ~10× the wall time vs. batched calls, with no cost benefit.
func (de *Engine) EmbedBooks(ctx context.Context, bookIDs []string) (map[string]EmbedStatus, error) {
	if de.embedClient == nil {
		return nil, fmt.Errorf("no embedding client configured")
	}
	results := make(map[string]EmbedStatus, len(bookIDs))
	if len(bookIDs) == 0 {
		return results, nil
	}

	type pending struct {
		id   string
		book *database.Book
		text string
		hash string
	}
	var todo []pending
	for _, id := range bookIDs {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		book, text, hash, status, terminal, err := de.prepBookEmbed(ctx, id)
		if err != nil {
			logger.InfoCtx(ctx, "dedup prep embed for", "id", id, "err", err)
			continue
		}
		if terminal {
			results[id] = status
			continue
		}
		todo = append(todo, pending{id: id, book: book, text: text, hash: hash})
	}

	if len(todo) == 0 {
		return results, nil
	}

	texts := make([]string, len(todo))
	for i, p := range todo {
		texts[i] = p.text
	}

	vecs, err := de.embedClient.EmbedBatch(ctx, texts)
	if err != nil {
		return results, fmt.Errorf("embed batch (%d books): %w", len(todo), err)
	}
	if len(vecs) != len(todo) {
		return results, fmt.Errorf("embed batch returned %d vectors for %d inputs", len(vecs), len(todo))
	}

	for i, p := range todo {
		if upErr := de.upsertEmbedding(ctx, database.Embedding{
			EntityType: "book",
			EntityID:   p.id,
			TextHash:   p.hash,
			Vector:     vecs[i],
			Model:      de.embedClient.Model(),
		}); upErr != nil {
			logger.InfoCtx(ctx, "dedup upsert embedding for", "p", p.id, "upErr", upErr)
			continue
		}
		de.annMirrorMissed(de.mirrorBookToChromem(ctx, p.book, vecs[i]))
		results[p.id] = EmbedStatusEmbedded
	}
	return results, nil
}

// mirrorBookToChromem writes the book's vector + filter metadata to the
// chromem ANN store. Without this mirror the chromem index drifts out of
// sync with the SQLite embeddings table — new embeds aren't indexed, and
// the dedup engine queries an empty (or stale) ANN store and either finds
// nothing or returns wrong matches.
//
// Best-effort: a failed write is logged here and never fails the caller's
// embed. The Pebble embedding row is the source of truth; the ANN store is
// just an index.
//
// The failure is ALSO returned, because "best-effort" is not the same as
// "unobservable". HydrateChromem counts it (BooksMirrorError keeps the graph
// incomplete, so BooksHydrated means "reached the graph"), and every other
// caller passes it to annMirrorMissed, which marks the graph diverged so its
// clean-stop marker stops vouching for a graph that lacks the row.
//
// A nil chromemStore means no ANN index is configured and is not a failure.
// Invalid input (nil book, empty vector) IS returned as an error rather than
// silently no-op'd, so a caller that counts arrivals cannot mistake a
// never-attempted write for a completed one.
func (de *Engine) mirrorBookToChromem(ctx context.Context, book *database.Book, vec []float32) error {
	if de.chromemStore == nil {
		return nil
	}
	if book == nil {
		return fmt.Errorf("chromem upsert book: nil book")
	}
	if len(vec) == 0 {
		return fmt.Errorf("chromem upsert book %s: empty vector", book.ID)
	}
	if err := de.upsertANN(ctx, "book", book.ID, vec, bookANNMeta(book)); err != nil {
		lifecycleLog.Warn("vector ANN store: upsert of book %s failed: %v", book.ID, err)
		return fmt.Errorf("chromem upsert book %s: %w", book.ID, err)
	}
	return nil
}

// bookANNMeta is the metadata a book carries in the ANN index. The stale
// snapshot reconcile compares it with the snapshot's metadata, so it must stay
// the one place this map is built.
func bookANNMeta(book *database.Book) map[string]string {
	primary := "true"
	if book.IsPrimaryVersion != nil && !*book.IsPrimaryVersion {
		primary = "false"
	}
	meta := map[string]string{
		"is_primary_version": primary,
	}
	if book.SeriesID != nil {
		meta["series_id"] = strconv.Itoa(*book.SeriesID)
	}
	if seq := seriesNumberOf(book); seq != "" {
		meta["series_sequence"] = seq
	}
	return meta
}

// EmbedAuthor generates and stores an embedding for the given author.
func (de *Engine) EmbedAuthor(ctx context.Context, authorID int) error {
	if de.embedClient == nil {
		return fmt.Errorf("no embedding client configured")
	}

	author, err := de.bookStore.GetAuthorByID(authorID)
	if err != nil {
		return fmt.Errorf("get author %d: %w", authorID, err)
	}
	if author == nil {
		return fmt.Errorf("author %d not found", authorID)
	}

	text := aitypes.BuildEmbeddingText("author", author.Name, "", "")
	hash := aitypes.TextHash(text)
	entityID := strconv.Itoa(authorID)

	existing, err := de.embedStore.Get("author", entityID)
	if err == nil && existing != nil && existing.TextHash == hash && de.embeddingModelMatches(existing.Model) {
		// Mirror to chromem on cache hits too — see mirrorBookToChromem
		// for the rationale (keeps ANN index in sync with sqlite).
		de.annMirrorMissed(de.mirrorAuthorToChromem(ctx, entityID, existing.Vector))
		return nil
	}

	vec, err := de.embedClient.EmbedOne(ctx, text)
	if err != nil {
		return fmt.Errorf("embed text: %w", err)
	}

	if err := de.upsertEmbedding(ctx, database.Embedding{
		EntityType: "author",
		EntityID:   entityID,
		TextHash:   hash,
		Vector:     vec,
		Model:      de.embedClient.Model(),
	}); err != nil {
		return err
	}
	de.annMirrorMissed(de.mirrorAuthorToChromem(ctx, entityID, vec))
	return nil
}

// EmbedBooksAsync submits all primary books that lack a current embedding to
// the OpenAI Batch API (/v1/embeddings) for offline processing. The batch
// completes within 24 hours; results are ingested by BatchPoller when the
// "embed_async" batch type completes.
//
// Returns the OpenAI batch ID and the number of books submitted. Returns an
// empty batchID (and count=0, err=nil) when all books are already embedded.
func (de *Engine) EmbedBooksAsync(ctx context.Context) (batchID string, count int, err error) {
	if de.embedClient == nil {
		return "", 0, fmt.Errorf("no embedding client configured")
	}
	// Only an endpoint that declares the batch API and serves the pinned
	// model can take the batch (books.embed_text_batch); with none the
	// submit fails with ai.ErrNoCapableEndpoint, and callers downgrade to the
	// synchronous per-book path (TOGGLE-2).

	books, err := de.getAllBooks()
	if err != nil {
		return "", 0, fmt.Errorf("load books: %w", err)
	}

	var items []aitypes.EmbedBatchItem
	for _, book := range books {
		if !hasUsableTitle(book.Title) {
			continue
		}
		authorName := ""
		if book.AuthorID != nil {
			if a, lookupErr := de.bookStore.GetAuthorByID(*book.AuthorID); lookupErr == nil && a != nil {
				authorName = a.Name
			}
		}
		seriesName := ""
		if book.SeriesID != nil {
			if s, lookupErr := de.bookStore.GetSeriesByID(*book.SeriesID); lookupErr == nil && s != nil {
				seriesName = s.Name
			}
		}
		text := aitypes.BuildBookEmbeddingText(book.Title, authorName, derefStr(book.Narrator), seriesName, seriesNumberOfCore(&book))
		hash := aitypes.TextHash(text)

		// Skip books that already have a current embedding.
		existing, getErr := de.embedStore.Get("book", book.ID)
		if getErr == nil && existing != nil && existing.TextHash == hash && de.embeddingModelMatches(existing.Model) {
			continue
		}
		items = append(items, aitypes.EmbedBatchItem{BookID: book.ID, Text: text})
	}

	if len(items) == 0 {
		return "", 0, nil
	}

	id, err := de.embedClient.SubmitBatch(ctx, items)
	if err != nil {
		return "", 0, fmt.Errorf("submit embedding batch: %w", err)
	}
	logger.InfoCtx(ctx, "dedup submitted async embedding batch for books", "id", id, "items_count", len(items))
	return id, len(items), nil
}

// mirrorAuthorToChromem writes an author embedding to the chromem index.
// Logs and returns the failure; see mirrorBookToChromem for the rationale on
// both halves of that.
func (de *Engine) mirrorAuthorToChromem(ctx context.Context, authorID string, vec []float32) error {
	if de.chromemStore == nil {
		return nil
	}
	// An empty authorID used to return silently here, which meant such a row
	// incremented AuthorsHydrated in the hydrate loop without ever reaching
	// the graph — the same counting lie the mirror-error bucket exists to
	// prevent, surviving in one corner.
	if authorID == "" {
		return fmt.Errorf("chromem upsert author: empty author id")
	}
	if len(vec) == 0 {
		return fmt.Errorf("chromem upsert author %s: empty vector", authorID)
	}
	if err := de.upsertANN(ctx, "author", authorID, vec, nil); err != nil {
		lifecycleLog.Warn("vector ANN store: upsert of author %s failed: %v", authorID, err)
		return fmt.Errorf("chromem upsert author %s: %w", authorID, err)
	}
	return nil
}

// annMirrorMissed records a failed mirror outside HydrateChromem: the Pebble
// row is there and the graph lacks it (or holds a stale copy), so the graph's
// clean-stop marker must not vouch for it. It marks the ANN store diverged
// when the store tracks that (database.SnapshotDivergence; the HNSW store
// does), and is a no-op for a nil error. The failure itself was logged where
// it happened.
func (de *Engine) annMirrorMissed(err error) {
	if err == nil {
		return
	}
	de.markANNDiverged(err.Error())
}

// markANNDiverged marks the ANN store diverged when it tracks that
// (database.SnapshotDivergence; the HNSW store does), so its clean-stop marker
// stops vouching for the snapshot.
func (de *Engine) markANNDiverged(reason string) {
	if d, ok := de.chromemStore.(database.SnapshotDivergence); ok {
		d.MarkDiverged(reason)
	}
}

// mirrorCachedBook mirrors a cache hit's stored embedding (row) into the
// graph. A failure marks the graph diverged (annMirrorMissed); HydrateChromem's
// sweep counts its own instead.
//
// A cache hit writes nothing to Pebble, so the verdict watch behind the
// clean-stop marker never sees it. When the hydrate rule would not index the
// row (classifyKnownBookRow; a non-primary version is the case that reaches here),
// the mirror has put a row in the graph that a boot's hydrate or reconcile
// leaves out, and the graph is marked diverged as well (R1-15 round-2 review,
// S2). This is a stopgap: the fix is a mirror that follows the hydrate rule
// (todo.d, "HNSW live mirror indexes non-primary books"). The fresh-embed path
// needs no such check, because its embedding write is a verdict write.
func (de *Engine) mirrorCachedBook(ctx context.Context, book *database.Book, row database.Embedding) {
	if err := de.mirrorBookToChromem(ctx, book, row.Vector); err != nil {
		de.annMirrorMissed(err)
		return
	}
	if de.classifyKnownBookRow(row, book) != annIndex {
		de.markANNDiverged(fmt.Sprintf("the live mirror indexed book %s, which a boot's hydrate leaves out", book.ID))
	}
}

// deleteBookFromChromem removes a book entry from the chromem ANN index.
// Called whenever EmbedBook deletes the SQLite embedding row (non-primary
// version, empty title, etc.) so the chromem index doesn't keep returning
// stale matches for a book that should no longer participate in dedup.
//
// chromem-go's Delete returns nil for missing IDs, so this is safe to call
// even when the entry doesn't exist. A failure is logged and marks the graph
// diverged (annMirrorMissed): the graph may still hold a book Pebble dropped.
func (de *Engine) deleteBookFromChromem(ctx context.Context, bookID string) {
	if de.chromemStore == nil || bookID == "" {
		return
	}
	if err := de.deleteANN(ctx, "book", bookID); err != nil {
		lifecycleLog.Warn("vector ANN store: delete of book %s failed: %v", bookID, err)
		de.annMirrorMissed(fmt.Errorf("chromem delete book %s: %w", bookID, err))
	}
}

// FullScan re-embeds stale entities and runs both Layer 1 (exact) and
// Layer 2 (embedding) dedup checks for every primary book in the library,
// followed by a second pass that composes the unified score for every book.
// The progress callback is invoked periodically with (phase, done, total).
// phase is "scan" during the Layer 1/2 pass and "score" during the unified
// composite-scoring pass — the two phases each iterate over all books, so
// callers should treat them as independent 0..total progressions rather than
// summing them.
//
// Layer 1 used to only run on ingest and metadata-apply events, which meant
// the `exact` bucket stayed at zero for libraries that hadn't seen new books
// since the initial backfill. Running it inside FullScan populates the
// bucket with the hash/ISBN/near-title-match candidates that were always
// there but never surfaced.
func (de *Engine) FullScan(ctx context.Context, progress func(phase string, done, total int)) error {
	_, span := dedupTracer.Start(ctx, "dedup.full_scan")
	defer span.End()

	// Unfiltered (includes non-primary version-group members): FullScan is
	// also the mechanism that keeps non-primary embeddings fresh as
	// calibration/QA datapoints. Layer-1 emitters and unified scoring are
	// no-ops for non-primary books (see getAllBooksUnfiltered doc comment);
	// only the Layer-2 findSimilarBooks call below needs an explicit gate.
	books, err := de.getAllBooksUnfiltered()
	if err != nil {
		err := fmt.Errorf("get all books: %w", err)
		span.RecordError(err)
		span.SetAttributes(attribute.Bool("error", true))
		return err
	}

	// Embedding chunk size — picked so the OpenAI request comfortably fits
	// under the 2048-input / 300K-token caps for text-embedding-3-large
	// while still amortising request overhead. Empirically, batches of
	// ~64 cut FullScan wall time and request count by an order of
	// magnitude vs. the previous one-call-per-book loop.
	const embedChunkSize = 64

	// Circuit-breaker state: if the embedding backend fails consecutively
	// (network unreachable, quota exhausted, etc.) we give up on Layer 2 for
	// the rest of this scan rather than hanging/retrying ~780 times.
	// embeddingsGaveUp is set after embedFailThreshold consecutive failures.
	const embedFailThreshold = 3
	var (
		embedConsecutiveFails int
		embeddingsGaveUp      bool
	)

	total := len(books)
	span.SetAttributes(attribute.Int("total_books", total))
	chunkIDs := make([]string, 0, embedChunkSize)
	chunkStart := 0
	// chunkIsPrimary tracks each ID's primary-ness alongside chunkIDs (the
	// outer loop has the full book object in scope; flushChunk only has IDs).
	// Reset alongside chunkIDs on every flush.
	chunkIsPrimary := make(map[string]bool, embedChunkSize)

	// flushChunk sends the accumulated book IDs to EmbedBooks and then runs
	// findSimilarBooks for each successfully embedded PRIMARY book. It now
	// returns the EmbedBooks error (if any) so the circuit-breaker above can
	// count consecutive failures; chunkIDs is always reset so we advance past
	// the failed chunk regardless. Non-primary books still get embedded
	// (calibration/QA datapoint) but never seed new dedup candidates.
	flushChunk := func(endIdx int) error {
		if len(chunkIDs) == 0 {
			return nil
		}
		statuses, err := de.EmbedBooks(ctx, chunkIDs)
		if err != nil {
			logger.ErrorCtx(ctx, "dedup full scan embed batch error", "chunkStart", chunkStart, "chunkIDs_count", len(chunkIDs), "err", err)
		}
		for _, id := range chunkIDs {
			st, ok := statuses[id]
			if !ok {
				continue
			}
			if !chunkIsPrimary[id] {
				continue
			}
			if st == EmbedStatusEmbedded || st == EmbedStatusCached {
				if simErr := de.findSimilarBooks(ctx, id); simErr != nil {
					logger.ErrorCtx(ctx, "dedup full scan similarity error for", "id", id, "simErr", simErr)
				}
			}
		}
		chunkIDs = chunkIDs[:0]
		for k := range chunkIsPrimary {
			delete(chunkIsPrimary, k)
		}
		chunkStart = endIdx
		return err // return the EmbedBooks error for circuit-breaker accounting
	}

	// --- Pass 1: Layer 1 exact checks (parallel) ---
	//
	// CONC-4 (docs/audits/2026-07-05-concurrency-single-threaded-hotspots.md):
	// this used to be the first half of a single `for range books` loop
	// shared with the Layer-2 embedding batching below. checkExactFileHash/
	// checkExactISBN/checkExactTitle/checkDurationMatch are each
	// self-contained per book (they read `books[i]` plus whatever the
	// bookStore returns for OTHER books; they never touch loop-carried state
	// from a previous iteration), so they shard cleanly across a bounded
	// worker pool exactly like the unified-scoring pass at the bottom of
	// this function (CONC-2). Two shared-write paths were checked before
	// parallelizing:
	//
	//   - Every check funnels candidate writes through upsertExactCandidate
	//     -> EmbeddingStore.UpsertCandidateNew, which canonicalises the pair
	//     key and does the read-check-write under its own s.mu (see
	//     internal/books/store/embedding_store.go) — concurrent upserts of the
	//     same pair from two workers are safe and idempotent. Verified by
	//     TestFullScanLayer1ParallelMatchesSerialCandidates below.
	//   - checkExactFileHash -> handleFileHashMatch can call
	//     mergeService.MergeBooks when AutoMergeEnabled is set. MergeBooks
	//     itself is an unguarded read-modify-write per book, so it is now
	//     serialized by a sync.Mutex INSIDE merge.Service.MergeBooks (see the
	//     mergeMu field on merge.Service) rather than relying on loop order
	//     the way the old serial code implicitly did.
	//
	// The bookStore/embedStore backend (PebbleStore) is itself safe for
	// concurrent reads/writes — see the CONC-2 comment on the scoring pass
	// below for details.
	//
	// Layer 2's chunk accumulation + circuit-breaker (chunkIDs, chunkStart,
	// chunkIsPrimary, embedConsecutiveFails, embeddingsGaveUp, flushChunk)
	// is loop-carried serial state and stays in the plain sequential Pass 2
	// loop below — it must NOT be parallelized.
	layer1Indices := make([]int, total)
	for i := range layer1Indices {
		layer1Indices[i] = i
	}
	// layer1Progress adapts FullScan's phase-prefixed progress(phase, done,
	// total) callback to progressCallbackReporter's plain progress(done,
	// total) shape (reused unchanged from BookSignatureScan/TASK-01), closing
	// over the "scan" phase name so Layer 1 progress reports under the same
	// phase the combined loop used to.
	layer1Progress := func(done, progTotal int) {
		if progress != nil {
			progress("scan", done, progTotal)
		}
	}
	err = taskkit.RunItems(ctx, &progressCallbackReporter{progress: layer1Progress}, layer1Indices,
		func(_ context.Context, i int) error {
			book := books[i]
			// checkExactFileHash/checkExactISBN/checkExactTitle/checkDurationMatch
			// are shared with non-Core call sites elsewhere in the package and
			// still take *database.Book; all four only read Core-safe fields
			// (FileHash/ID/Title/AuthorID/Duration/ISBN/ASIN), so converting
			// via ToBook() here is a lossless read-only projection, not a
			// writeback (see BookCore.ToBook doc comment).
			bFull := book.ToBook()

			// Resolve author name once — used by Layer 1 title/hash checks.
			authorName := ""
			if book.AuthorID != nil {
				if author, err := de.bookStore.GetAuthorByID(*book.AuthorID); err == nil && author != nil {
					authorName = author.Name
				}
			}

			// Layer 1 exact checks (file hash, ISBN/ASIN, near-identical
			// title, duration match). Cheap and synchronous, no API calls.
			if _, err := de.checkExactFileHash(ctx, &bFull, authorName); err != nil {
				logger.ErrorCtx(ctx, "dedup full scan hash check error for", "book", book.ID, "err", err)
			}
			if err := de.checkExactISBN(ctx, &bFull); err != nil {
				logger.ErrorCtx(ctx, "dedup full scan ISBN check error for", "book", book.ID, "err", err)
			}
			if err := de.checkExactTitle(ctx, &bFull, authorName); err != nil {
				logger.ErrorCtx(ctx, "dedup full scan title check error for", "book", book.ID, "err", err)
			}
			if err := de.checkDurationMatch(ctx, &bFull, authorName); err != nil {
				logger.ErrorCtx(ctx, "dedup full scan duration check error for", "book", book.ID, "err", err)
			}
			return nil
		},
		taskkit.ItemsOptions{Concurrency: runtime.NumCPU()},
	)
	if err != nil {
		return err
	}

	// --- Pass 2: Layer 2 embedding batch accumulation + flush (serial) ---
	//
	// chunkIDs/chunkStart/chunkIsPrimary/embedConsecutiveFails/
	// embeddingsGaveUp are mutated across iterations by flushChunk, so this
	// pass stays a plain sequential loop exactly as before — see the Pass 1
	// comment above for why it cannot be sharded.
	for i, book := range books {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// Layer 2 embedding: accumulate IDs and flush in batches to keep
		// OpenAI calls coalesced. findSimilarBooks runs after each batch
		// flush so similarity work overlaps with the embedding work for
		// the next chunk in flight.
		//
		// Guarded by embeddingsEnabled() (client present + config flag) and
		// the circuit-breaker flag. When the flag is false from the start,
		// no API calls are made at all. When the breaker trips mid-scan,
		// remaining chunks are skipped; Layer 1 candidates already written
		// are unaffected and the scan completes normally.
		if de.embeddingsEnabled() && !embeddingsGaveUp {
			chunkIDs = append(chunkIDs, book.ID)
			chunkIsPrimary[book.ID] = !isNonPrimaryVersionCore(&book)
			if len(chunkIDs) >= embedChunkSize {
				if err := flushChunk(i + 1); err != nil {
					embedConsecutiveFails++
					if embedConsecutiveFails >= embedFailThreshold {
						embeddingsGaveUp = true
						logger.WarnCtx(ctx, "dedup full-scan: embeddings unavailable after consecutive failures — completing scan with Layer-1 + signature only",
							"consecutive_failures", embedConsecutiveFails,
							"books_processed_so_far", i+1,
							"total_books", total,
						)
					}
				} else {
					embedConsecutiveFails = 0
				}
			}
		}

		if progress != nil && (i%10 == 0 || i == total-1) {
			progress("scan", i+1, total)
		}
	}

	// Final partial chunk — only if embeddings are still active.
	if de.embeddingsEnabled() && !embeddingsGaveUp {
		if err := flushChunk(total); err != nil {
			logger.ErrorCtx(ctx, "dedup full scan final embed chunk error", "err", err)
		}
	}

	// --- Unified composite scoring (T014) ---
	// Second pass over all books: for each book, compose a unified score from
	// all signals emitted by the Layer 1 + Layer 2 passes above and persist
	// ScoreBreakdown/Band/FormulaVersion alongside the existing
	// Layer/Similarity fields for backward compat.
	//
	// WHY a second pass: the embedding batching in flushChunk means that
	// findSimilarBooks (which writes the embedding candidate rows consumed by
	// runUnifiedScoringForBook) may not have run yet for a given book when we
	// are still iterating the book loop above.  Running the scoring pass after
	// flushChunk(total) guarantees all embedding candidates are written.
	//
	// CONC-2 (docs/audits/2026-07-05-concurrency-single-threaded-hotspots.md):
	// This loop was a single-threaded `for range books` that pinned one core
	// for hours on a full library. Each book is scored independently —
	// runUnifiedScoringForBook is self-contained per book (its collector
	// caches live on its own stack; see the function body above), so we shard
	// it across a bounded worker pool sized to runtime.NumCPU() via
	// taskkit.RunItems. The only shared resource touched concurrently is the
	// bookStore/embedStore backend (PebbleStore), which is safe for
	// concurrent reads/writes (internal mutexes around counter/op-CAS state,
	// an atomic pointer for the warm in-memory query layer, and the
	// underlying cockroachdb/pebble.DB is itself concurrency-safe) — see
	// internal/books/store/pebble_store.go.
	//
	// Per-book errors are logged and swallowed (never returned), exactly as
	// the serial loop did, so a scoring failure for one book cannot abort or
	// skip the rest. taskkit.RunItems polls ctx.Done() between items itself,
	// so the manual `if ctx.Err() != nil { break }` check the serial loop used
	// is dropped here; on cancellation RunItems returns ctx.Err(), which is
	// now propagated (the sibling BookSignatureScan shard above does the
	// same) rather than silently swallowed.
	scoreTotal := len(books)
	scoreIndices := make([]int, scoreTotal)
	for i := range scoreIndices {
		scoreIndices[i] = i
	}
	// scoreProgress adapts FullScan's phase-prefixed progress(phase, done,
	// total) callback to progressCallbackReporter's plain progress(done,
	// total) shape (reused unchanged from BookSignatureScan/TASK-01) by
	// closing over the "score" phase name.
	scoreProgress := func(done, total int) {
		if progress != nil {
			progress("score", done, total)
		}
	}
	// One ladder per scan: snapshot the score config ONCE here, not per book
	// inside the workers, so a SetScoreConfig landing mid-scan cannot band
	// half the library under the old ladder and half under the new one.
	//
	// This does NOT make a mid-scan ladder swap harmless. The swap's re-band
	// (Rescore, whether called inline by ReloadScoreConfig or queued as the
	// dedup.rescore op) only fixes rows that already existed when it ran;
	// rows this pass writes AFTERWARDS still carry the superseded ladder's
	// band. That is why dedup.rescore shares dedup.full-scan's ConcurrencyKey
	// — the two are serialized against each other rather than racing. A ladder
	// change made mid-scan is still worth a follow-up rescore once the scan
	// finishes.
	scanScoreCfg := de.ScoreConfig()
	err = taskkit.RunItems(ctx, &progressCallbackReporter{progress: scoreProgress}, scoreIndices,
		func(ctx context.Context, i int) error {
			book := books[i]
			authorName := ""
			if book.AuthorID != nil {
				if author, err := de.bookStore.GetAuthorByID(*book.AuthorID); err == nil && author != nil {
					authorName = author.Name
				}
			}
			// runUnifiedScoringForBook only reads book.ID directly and passes
			// book into Collect*(bookStore, book) helpers that read Core-safe
			// identifier/duration/hash fields — see its call sites' field
			// usage. ToBook() is a lossless read-only projection here (no
			// writeback).
			bFull := book.ToBook()
			if err := de.runUnifiedScoringForBook(ctx, &bFull, authorName, scanScoreCfg); err != nil {
				logger.ErrorCtx(ctx, "dedup full scan unified scoring error for", "book", book.ID, "err", err)
			}
			return nil
		},
		taskkit.ItemsOptions{Concurrency: runtime.NumCPU()},
	)
	if err != nil {
		return err
	}

	return nil
}

// PurgeStaleCandidates deletes book-dedup-candidate rows that are no longer
// meaningful under the current rules:
//
//   - either side references a non-primary version-group member (their
//     identity is owned by their group's primary, not the row itself)
//   - both sides belong to the same version_group_id (the version-group
//     system already knows they are the same logical book)
//
// Returns the number of rows deleted. Intended to be called once at startup
// after the backfill completes and again at the start of a user-triggered
// Re-scan so the candidate table stays clean after the Layer 1 + Layer 2
// rules tighten.
// CleanupCandidatesAfterMerge marks dedup candidate rows referencing any of
// the given merged-away book IDs as status="merged" so the candidates UI drops
// them on its next refresh. Without this, candidate Y comparing book B vs book
// C remains pending after book B was collapsed into book A by a separate
// candidate row — clicking Merge on Y then 500s ("book not found"), the
// 409-hotfix path in PR #1160 notwithstanding.
//
// Best-effort: per-ID errors are logged, not returned. Returns total rows
// transitioned across all IDs.
func (de *Engine) CleanupCandidatesAfterMerge(mergedAwayBookIDs []string) int {
	return de.cleanupCandidatesAfterMerge(context.Background(), mergedAwayBookIDs)
}

// cleanupCandidatesAfterMerge is CleanupCandidatesAfterMerge with each write
// through ctx's gate (write_gate.go).
func (de *Engine) cleanupCandidatesAfterMerge(ctx context.Context, mergedAwayBookIDs []string) int {
	if de == nil || de.embedStore == nil || len(mergedAwayBookIDs) == 0 {
		return 0
	}
	total := 0
	for _, id := range mergedAwayBookIDs {
		if id == "" {
			continue
		}
		n, err := de.markCandidatesMerged(ctx, "book", id)
		if err != nil {
			slog.Warn("dedup cleanup candidates after merge", "book_id", id, "err", err)
			continue
		}
		total += n
	}
	if total > 0 {
		slog.Info("dedup cleanup candidates after merge",
			"merged_away_count", len(mergedAwayBookIDs),
			"orphan_candidates_marked_merged", total,
		)
	}
	return total
}

// RescoreResult is returned by Engine.Rescore. It summarises how many
// candidates changed band (per-band breakdown), how many were skipped
// (no stored signals, i.e. pre-unified-pipeline rows), and whether the
// changes were persisted (apply=true) or are dry-run only.
type RescoreResult struct {
	// Inspected is the total number of pending candidates examined.
	Inspected int `json:"inspected"`
	// Skipped is the count of candidates with no stored signal set
	// (pre-T015 rows; re-scoring without signals is impossible).
	Skipped int `json:"skipped"`
	// SkippedManual is the count of manual (human-pinned) candidates left
	// un-rescored. A pinned row is review-queue-only: no automated pass
	// re-bands it (automated_guard.go).
	SkippedManual int `json:"skipped_manual"`
	// Changed is the count of candidates whose band or score changed.
	Changed int `json:"changed"`
	// Written is the count of changed candidates the store CONFIRMED it wrote
	// (apply=true only). It is counted from what UpdateCandidateScores reports
	// applied, not inferred as Changed-WriteErrors: a run cancelled mid-pass
	// leaves rows counted in Changed that were never even attempted, so the
	// subtraction overstates what landed. Written + WriteErrors can therefore
	// be less than Changed, and that gap is real, not a bookkeeping error.
	Written int `json:"written,omitempty"`
	// Applied is true when changes were written back to the store.
	Applied bool `json:"applied"`
	// WriteErrors is the count of changed candidates whose new score/band
	// could NOT be written back (apply=true only). Each one is also logged.
	// Non-zero means the store still carries the previous ladder's band for
	// those rows — callers that promise "re-banded" must treat it as failure.
	WriteErrors int `json:"write_errors,omitempty"`
	// BandDeltas maps old_band→new_band to occurrence count.
	// Key format: "<old>→<new>" (e.g. "HIGH→CERTAIN").
	BandDeltas map[string]int `json:"band_deltas,omitempty"`
}

// Rescore re-runs unified.ComposeScore over the stored signal set of every
// pending candidate and returns a summary of band changes.
//
// "Stored signal sets only" means no re-collection or re-embedding: only
// candidates that have a non-nil ScoreBreakdown (i.e., were scored by the
// T015+ unified pipeline) are eligible. Pre-unified-pipeline rows are
// counted as Skipped.
//
// By default (apply=false) this is a dry-run: scores are computed but NOT
// written back to the store. Set apply=true to persist new scores and bands;
// this is the equivalent of "re-calibrate in production". The T016 HTTP
// handler exposes this via the {"apply": true} body pattern already used by
// emb-reencode and purge-legacy-fp.
func (de *Engine) Rescore(ctx context.Context, apply bool) (RescoreResult, error) {
	// Guard the target the WRITES use, not just embedStore: rescoreStore()
	// prefers an injected rescoreWriter and only falls back to embedStore, so
	// checking embedStore alone tests a different object than the one the
	// flush below writes through. Reading still needs embedStore.
	if de.embedStore == nil || de.rescoreStore() == nil {
		return RescoreResult{}, fmt.Errorf("dedup rescore: no candidate store configured")
	}

	candidates, _, err := de.embedStore.ListCandidates(database.CandidateFilter{
		Status: "pending",
		Limit:  wholeBacklogCandidateLimit,
	})
	if err != nil {
		return RescoreResult{}, fmt.Errorf("rescore: list candidates: %w", err)
	}
	// "No silent caps": paginateCandidates hard-slices after the
	// similarity-desc sort, so hitting the limit exactly means an unknown tail
	// of pending candidates was NOT rescored — say so instead of silently
	// processing only the top-similarity subset (the old 100K limit did
	// exactly that on >100K-pending backlogs).
	if len(candidates) == wholeBacklogCandidateLimit {
		logger.WarnCtx(ctx, "dedup rescore: candidate list truncated at limit — some pending candidates were not rescored",
			"limit", wholeBacklogCandidateLimit,
		)
	}

	cfg := de.ScoreConfig()
	result := RescoreResult{
		Applied:    apply,
		BandDeltas: make(map[string]int),
	}

	// Writes are batched, not one-per-row: the per-row path forces a
	// pebble.Sync per candidate, which is the fsync-per-row pattern
	// candidateWriteOpts documents as the 2026-07-06 nine-hour stall, and this
	// loop runs over the WHOLE pending backlog (27k+ rows in prod). Each batch
	// commits NoSync under the store's own mutex; one Sync follows the last
	// batch. (PR #3052 follow-up, D4.)
	var pending []database.CandidateScoreUpdate
	flush := func() {
		if len(pending) == 0 {
			return
		}
		applied, failed, err := de.updateCandidateScores(ctx, pending)
		result.Written += applied
		switch {
		case err != nil:
			result.WriteErrors += len(pending)
			logger.WarnCtx(ctx, "dedup rescore: candidate score batch failed",
				"batch_size", len(pending), "err", err)
		case len(failed) > 0:
			result.WriteErrors += len(failed)
			logger.WarnCtx(ctx, "dedup rescore: some candidate rows could not be re-banded",
				"count", len(failed), "candidate_ids", failed)
		}
		pending = pending[:0]
	}

	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			// Rows already banded into `pending` were counted in Changed but
			// will never be written — the batch is abandoned with the run.
			// Count them as write errors so a cancelled re-band reports the
			// same partial state as a failed one instead of silently claiming
			// them.
			result.WriteErrors += len(pending)
			// Everything ALREADY flushed went out NoSync (see the flush
			// comment). Returning here without a Sync would leave those rows
			// durable only once Pebble happens to flush its memtable, while
			// result.Written counts them as written — an honest count resting
			// on a dishonest durability claim. Cancellation is not a reason to
			// skip the fsync; it is a reason to do it now.
			if apply && result.Written > 0 {
				if syncErr := de.syncCandidateWrites(ctx); syncErr != nil {
					logger.ErrorCtx(ctx, "dedup rescore: cancelled run could not sync the rows it had already written",
						"written", result.Written, "err", syncErr)
				}
			}
			return result, err
		}
		result.Inspected++
		// A pinned scanner row keeps its stored breakdown, so it would be
		// re-banded like any other. It is left alone. A pin that lands after
		// this list is caught by UpdateCandidateScores, which re-checks under
		// the pin's own lock.
		if database.IsManualCandidate(cand) {
			result.SkippedManual++
			continue
		}
		// A provenance-only breakdown (an exact rule's record of why the row
		// exists, no score) is not a scoring result: there is nothing to
		// re-band, and composing it would only report a score of 0.
		if cand.ScoreBreakdown == nil || len(cand.ScoreBreakdown.Signals) == 0 || cand.ScoreBreakdown.IsProvenanceOnly() {
			result.Skipped++
			continue
		}
		sb := cand.ScoreBreakdown
		newScore := unified.ComposeScore(sb.Signals, sb.Suppressors, cfg, sb.Pair)
		if newScore.Band == cand.Band && newScore.Score == sb.Score {
			continue // no change
		}
		result.Changed++
		deltaKey := cand.Band + "→" + newScore.Band
		result.BandDeltas[deltaKey]++

		if apply {
			pending = append(pending, database.CandidateScoreUpdate{
				ID:             cand.ID,
				Score:          &newScore,
				Band:           newScore.Band,
				FormulaVersion: newScore.Formula,
			})
			if len(pending) >= rescoreWriteBatchSize {
				flush()
			}
		}
	}
	if apply {
		flush()
		// ONE fsync for the whole pass. Every batch above committed NoSync;
		// without this the run's writes are durable only once Pebble happens
		// to flush its memtable. See EmbeddingStore.SyncCandidateWrites.
		if len(candidates) > 0 {
			if err := de.syncCandidateWrites(ctx); err != nil {
				logger.ErrorCtx(ctx, "dedup rescore: final sync failed; re-banded rows are not yet durable", "err", err)
				return result, fmt.Errorf("rescore: sync candidate writes: %w", err)
			}
		}
	}

	logger.InfoCtx(ctx, "dedup rescore",
		"inspected", result.Inspected,
		"skipped", result.Skipped,
		"skipped_manual", result.SkippedManual,
		"changed", result.Changed,
		"applied", result.Applied,
		"written", result.Written,
		"write_errors", result.WriteErrors,
	)
	return result, nil
}

func (de *Engine) PurgeStaleCandidates(ctx context.Context) (int, error) {
	_, span := dedupTracer.Start(ctx, "dedup.purge_stale_candidates")
	defer span.End()

	if de.embedStore == nil || de.bookStore == nil {
		span.SetAttributes(attribute.Bool("no_stores", true))
		return 0, nil
	}

	// First, canonicalize existing rows so duplicate-direction pairs
	// collapse into a single logical row. This has to run BEFORE the
	// stale-rule sweep below because otherwise we'd list the same pair
	// twice (once as (A,B), once as (B,A)) and maybe delete one copy
	// based on one rule and leave the other copy to cause confusion.
	if rewritten, deleted, err := de.canonicalizeCandidates(ctx); err != nil {
		logger.InfoCtx(ctx, "dedup canonicalize candidates", "err", err)
	} else if rewritten > 0 || deleted > 0 {
		logger.InfoCtx(ctx, "dedup canonicalized candidate pair(s), deleted duplicate(s)", "rewritten", rewritten, "deleted", deleted)
	}

	// CRITICAL: Only purge PENDING candidates. Merged and dismissed rows
	// are historical records the user explicitly wants to keep — they're
	// what populates the Merged / Dismissed tabs and lets the user see
	// what they've already actioned. Without this filter, every rescan
	// would delete every previously-merged candidate (because merged
	// books share a version_group_id, which is one of the stale-rule
	// conditions below), making the Merged tab useless.
	// PH-3c: raised from 100K to 1M so a large library's tail of stale candidates
	// is not silently left un-purged across runs.
	candidates, _, err := de.embedStore.ListCandidates(database.CandidateFilter{
		EntityType: "book",
		Status:     "pending",
		Limit:      wholeBacklogCandidateLimit,
	})
	if err != nil {
		err := fmt.Errorf("list candidates: %w", err)
		span.RecordError(err)
		span.SetAttributes(attribute.Bool("error", true))
		return 0, err
	}
	if len(candidates) == wholeBacklogCandidateLimit {
		logger.WarnCtx(ctx, "dedup purge stale: candidate list truncated at limit — some pending candidates were not examined",
			"limit", wholeBacklogCandidateLimit,
		)
	}

	// Memoise book lookups so a book referenced by many candidates is only
	// fetched once per purge run.
	type bookMeta struct {
		isNonPrimary   bool
		emptyTitle     bool
		versionGroupID string
		seriesNumber   string
		normTitle      string
		filePath       string
		missing        bool
		retired        bool
	}
	cache := make(map[string]bookMeta, len(candidates)*2)
	lookup := func(id string) bookMeta {
		if m, ok := cache[id]; ok {
			return m
		}
		b, err := de.bookStore.GetBookByID(id)
		m := bookMeta{}
		if err != nil || b == nil {
			m.missing = true
			cache[id] = m
			return m
		}
		if b.IsPrimaryVersion != nil && !*b.IsPrimaryVersion {
			m.isNonPrimary = true
		}
		if !hasUsableTitle(b.Title) {
			m.emptyTitle = true
		}
		if b.VersionGroupID != nil {
			m.versionGroupID = *b.VersionGroupID
		}
		m.seriesNumber = seriesNumberOf(b)
		m.normTitle = normalizeTitle(b.Title)
		m.filePath = b.FilePath
		m.retired = b.IsRetired()
		cache[id] = m
		return m
	}

	deleted := 0
	for _, c := range candidates {
		select {
		case <-ctx.Done():
			return deleted, ctx.Err()
		default:
		}

		// Manual candidates are exempt: the rules below judge whether a
		// SCANNER would still emit the pair, and a hand-enqueued pair has no
		// scanner. The same-directory rule alone matches the shape a human
		// most often enqueues (a shell book sitting in another book's folder).
		if database.IsManualCandidate(c) {
			continue
		}

		a := lookup(c.EntityAID)
		b := lookup(c.EntityBID)

		// Two live book rows at one cleaned path are review-queue-only by
		// owner decision (automated_guard.go): no purge rule below may
		// delete the pair, not only the same-directory one. A shared
		// version group is the likeliest way this shape would otherwise be
		// purged. A pair with a missing side still falls through.
		if !a.missing && !b.missing && a.filePath != "" && b.filePath != "" &&
			filepath.Clean(a.filePath) == filepath.Clean(b.filePath) {
			continue
		}

		stale := false
		switch {
		case a.missing || b.missing:
			// One side no longer exists — the candidate can't be actioned.
			stale = true
		case a.retired || b.retired:
			// One side is in the trash or merged into another book. No
			// emitter pairs a retired book (collectors skip soft-deleted
			// rows), so the row is a leftover from before the merge/trash;
			// a pair between the live merge target and the other book is
			// the scanner's to emit on its own. Prod 2026-12-09: 1,720 of
			// 2,304 pending title_leak rows had a retired side.
			stale = true
		case a.isNonPrimary || b.isNonPrimary:
			stale = true
		case a.emptyTitle || b.emptyTitle:
			// One or both books have no usable title — their embedding
			// was garbage and any similarity match they produced is noise.
			stale = true
		case a.versionGroupID != "" && a.versionGroupID == b.versionGroupID:
			stale = true
		case a.seriesNumber != "" && b.seriesNumber != "" && a.seriesNumber != b.seriesNumber:
			// Distinct volumes of a numbered series (detected via a
			// structured field or an explicit "book/bk/vol/#" marker).
			stale = true
		case titlesDifferOnlyInDigits(a.normTitle, b.normTitle):
			// Fallback: normalized titles differ only in digit content,
			// meaning they're different volumes of a series whose marker
			// the explicit regex didn't match. "Reclaiming Honor bk 6"
			// vs "Reclaiming Honor bk 7" is the canonical example.
			stale = true
		case a.filePath != "" && b.filePath != "" &&
			filepath.Clean(a.filePath) != filepath.Clean(b.filePath) &&
			filepath.Dir(a.filePath) == filepath.Dir(b.filePath):
			// Both books reside in the same directory — they are chapter-files
			// of the same multi-file audiobook, not independent duplicates.
			//
			// EXCLUDES the same-cleaned-path shape (CHAPTER-SUBFOLDER-NN-ROWS,
			// 2026-09-25): filepath.Dir of two IDENTICAL paths is trivially
			// equal, so without this exclusion this rule purged the exact
			// same-path candidates the owner said must stay in the review
			// queue, on every purge-stale run. Two rows at one path are never
			// chapters — they still fall through the other case arms and stay
			// pending for a human, tagged same_path by upsertExactCandidate /
			// runUnifiedScoringForBook.
			stale = true
		}
		if !stale {
			continue
		}
		if err := de.deleteCandidate(ctx, c.ID); err != nil {
			logger.InfoCtx(ctx, "dedup purge stale candidate", "c", c.ID, "err", err)
			continue
		}
		deleted++
	}
	span.SetAttributes(attribute.Int("candidates_deleted", deleted))
	return deleted, nil
}

// getAllBooks fetches all PRIMARY-version books in a single pass. It backs
// the candidate-generation scans (AcoustIDScan, BookSignatureScan,
// EmbedBooksAsync) that must only ever pair primary books against each other.
// Non-primary version-group members are filtered out so those scans never
// process them (their identity is owned by the primary) and similarity
// scanning only produces primary-vs-primary candidate pairs.
//
// FullScan uses the unfiltered sibling getAllBooksUnfiltered instead, because
// it also drives embedding generation (a non-primary book's embedding is a
// useful calibration/QA datapoint even though it can't seed a new dedup
// candidate — see isNonPrimaryVersion gates around findSimilarBooks).
//
// Previously this used batched pagination (500 per page, ~48 batches for
// a 24K-book library). Each batch re-opened a Pebble iterator and walked
// from the start to the target offset before yielding results, producing
// O(n²) iterator ops per FullScan — ~576K reads for a 24K-book library.
// Passing limit=0 tells the store to return everything in one iteration,
// which is O(n). The memory cost is ~50MB for 24K Book structs — same
// order of magnitude as the old cumulative batch allocation and far
// cheaper than the wasted CPU on re-walked iterators.
func (de *Engine) getAllBooks() ([]database.BookCore, error) {
	batch, err := de.bookStore.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, err
	}
	filtered := make([]database.BookCore, 0, len(batch))
	for _, b := range batch {
		if b.IsPrimaryVersion != nil && !*b.IsPrimaryVersion {
			continue
		}
		filtered = append(filtered, b)
	}
	return filtered, nil
}

// getAllBooksUnfiltered fetches every book in the library, including
// non-primary version-group members. FullScan uses this (instead of
// getAllBooks) so non-primary books still get an embedding computed/cached
// as a calibration/QA datapoint. This is safe for the rest of FullScan's
// pipeline: every Layer-1 candidate emitter routes through
// upsertExactCandidate, which already drops any pair where either side is
// non-primary (isNonPrimaryVersion), and runUnifiedScoringForBook is a no-op
// for a book with zero pending candidates — which a non-primary book always
// has, since it can never appear in a candidate pair. Only the Layer-2
// findSimilarBooks call needs an explicit gate; see flushChunk in FullScan.
func (de *Engine) getAllBooksUnfiltered() ([]database.BookCore, error) {
	return de.bookStore.GetAllBooksCore(0, 0)
}

// getAllPrimaryBooksWithFullFields fetches all primary-version books via
// GetAllBooksFullFrom instead of GetAllBooks. Under the production default
// (PebbleStore.UseMemDB=true), GetAllBooks(0,0) returns memdb-projected Book
// copies with BookSigV1/BookSigV1Mask/BookSigSegments stripped to nil (see
// stripBookForMemdb's doc comment: "Predicates that filter by these fields
// silently miss against stripped books... route through GetBookByID
// instead"). BookSignatureScan's own filter — `b.BookSigV1 != nil` — is
// exactly such a predicate, so under UseMemDB=true it silently matched zero
// books and every full-scan pairwise comparison compared nothing, with no
// error surfaced. GetAllBooksFullFrom already implements the memdb-bypass
// pattern the strip comment recommends (walks the ID index, then fetches
// each book via GetBookByID, which always reads full Pebble JSON regardless
// of UseMemDB) — reuse it here instead of adding a new store method.
func (de *Engine) getAllPrimaryBooksWithFullFields() ([]database.Book, error) {
	batch, err := de.bookStore.GetAllBooksFullFrom("", 0)
	if err != nil {
		return nil, err
	}
	filtered := make([]database.Book, 0, len(batch))
	for _, b := range batch {
		if b.IsPrimaryVersion != nil && !*b.IsPrimaryVersion {
			continue
		}
		filtered = append(filtered, b)
	}
	return filtered, nil
}

// LLMReviewHooks are the optional callbacks RunLLMReviewWithHooks reports
// through. Both may be nil.
type LLMReviewHooks struct {
	// Progress is invoked while building review inputs: every 100 pairs and once
	// at the end, with (built-so-far, total-candidates).
	Progress ProgressCallback
	// Heartbeat is invoked at every point the run is still alive but has no
	// countable progress: after each page of a candidate listing and right
	// before the batch is submitted. The op maps it to the registry's liveness
	// clock. It is separate from Progress because a plugin builds its progress
	// bar from the first Progress total, and a phase frame has no total yet.
	Heartbeat func(message string)
}

// LLMReviewConfigured reports whether RunLLMReviewWithHooks will do any work: it returns
// immediately, without error, when no enabled LLM parser is wired.
func (de *Engine) LLMReviewConfigured() bool {
	return de.llmParser != nil && de.llmParser.IsEnabled()
}

// RunLLMReviewWithHooks processes ambiguous candidates through LLM review
// (Layer 3). Pending embedding-layer book candidates whose similarity falls in
// [LLMBookLow, LLMBookHigh] and author candidates in [LLMAuthorLow,
// LLMAuthorHigh] are listed, enriched with entity metadata, batched, and
// submitted to the OpenAI chat LLM as one async aijobs batch. Verdicts are
// persisted later, when the batch completes, via UpdateCandidateLLM (which also
// sets layer='llm'). Candidates already at layer='llm' are skipped: rerunning
// is cheap in bookkeeping but expensive in API calls, so callers use
// UpsertCandidate to clear the layer back to 'embedding' for a re-review.
// Candidates a dedup review job not yet settled already carries are skipped
// too (ai.DedupReviewInFlightCandidates), so a re-run after a restart, or a
// run started while the last batch is still at OpenAI, never submits a
// second paid batch for them.
//
// hooks.Progress is optional (H9, 2026-07 error-correction sweep): the
// input-building loop can iterate up to LLMMaxPairsPerRun (default 10K) pairs,
// each doing a store read per side via buildPairInput, inside a 120-minute op
// timeout. Without it the op reports nothing between "starting" and "job
// submitted", which is indistinguishable from a hang. It is invoked every 100
// pairs (and once at the end) with (built-so-far, total-candidates).
// hooks.Heartbeat covers the phases that have no countable progress.
//
// Cancellation is checked between listing pages, between the book and author
// listings, at the top of every build-loop iteration and before the batch is
// submitted. ctx also reaches the submit's HTTP calls, so a cancel during the
// submit aborts the call in flight: during the file upload the aijob is marked
// failed; during the batch create the aijob stays pending (the batch may
// already exist at OpenAI) until ReconcileOrphans / WriteOffUnlinked settles
// it. Only the aijob row write ignores ctx.
func (de *Engine) RunLLMReviewWithHooks(ctx context.Context, hooks LLMReviewHooks) error {
	if !de.LLMReviewConfigured() {
		logger.InfoCtx(ctx, "dedup LLM review skipped — llmParser not configured")
		return nil
	}
	if de.embedStore == nil {
		return fmt.Errorf("dedup: LLM review requires embedStore")
	}
	heartbeat := func(msg string) {
		if hooks.Heartbeat != nil {
			hooks.Heartbeat(msg)
		}
	}

	bookCandidates, err := de.listAmbiguousCandidates(ctx, "book", de.LLMBookLow, de.LLMBookHigh, heartbeat)
	if err != nil {
		return fmt.Errorf("list ambiguous book candidates: %w", err)
	}
	authorCandidates, err := de.listAmbiguousCandidates(ctx, "author", de.LLMAuthorLow, de.LLMAuthorHigh, heartbeat)
	if err != nil {
		return fmt.Errorf("list ambiguous author candidates: %w", err)
	}

	allCandidates := append(bookCandidates, authorCandidates...)
	// Leave out every candidate a dedup review job not yet settled already
	// carries: its verdict is paid for and on its way. Without this a run
	// re-started after a restart that hit after (or during) the submit, or a
	// scheduled run that fires before the last batch completes, lists the
	// same pending pairs and pays for a second batch on them. Done before the
	// per-run cap, so held pairs do not take capped slots.
	{
		held, err := de.llmParser.DedupReviewInFlight(ctx)
		if err != nil {
			return fmt.Errorf("list candidates already under review: %w", err)
		}
		if len(held) > 0 {
			kept := allCandidates[:0]
			for _, c := range allCandidates {
				if !held[c.ID] {
					kept = append(kept, c)
				}
			}
			logger.InfoCtx(ctx, "dedup LLM review skipping candidates already in an unsettled review batch",
				"held", len(held), "skipped", len(allCandidates)-len(kept))
			allCandidates = kept
		}
	}
	if de.LLMMaxPairsPerRun > 0 && len(allCandidates) > de.LLMMaxPairsPerRun {
		allCandidates = allCandidates[:de.LLMMaxPairsPerRun]
	}
	if len(allCandidates) == 0 {
		logger.InfoCtx(ctx, "dedup LLM review found no pending ambiguous candidates")
		return nil
	}
	logger.InfoCtx(ctx, "dedup LLM review starting — pair(s) queued", "allCandidates_count", len(allCandidates))

	reportProgress := hooks.Progress

	// Build inputs alongside an index→candidate map for verdict routing.
	total := len(allCandidates)
	inputs := make([]aitypes.DedupPairInput, 0, total)
	byIndex := make(map[int]database.DedupCandidate, total)
	for i, c := range allCandidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		input, ok := de.buildPairInput(i, c)
		if !ok {
			logger.InfoCtx(ctx, "dedup skipping candidate — could not load entities", "c", c.ID)
		} else {
			inputs = append(inputs, input)
			byIndex[i] = c
		}
		if reportProgress != nil && ((i+1)%100 == 0 || i+1 == total) {
			reportProgress(i+1, total, fmt.Sprintf("building LLM review inputs: %d/%d pairs", i+1, total))
		}
	}
	if len(inputs) == 0 {
		return nil
	}

	// Build byIndex as map[int]int64 for the aijobs payload.
	byIndexIDs := make(map[int]int64, len(byIndex))
	for idx, c := range byIndex {
		byIndexIDs[idx] = c.ID
	}

	// Marshalling the inputs, the job row, the batch file upload and the batch
	// create all follow with no countable progress: say we are alive, and stop
	// here if the run was canceled while the inputs were being built.
	heartbeat(fmt.Sprintf("submitting LLM review batch: %d pairs", len(inputs)))
	if err := ctx.Err(); err != nil {
		return err
	}
	// One gated write: the submit stores the router's job row (and sends the
	// batch). The books gate stamps it embeddings, the stand-in
	// seams.d/F5-04.md records for the job row (no ResAIJobs exists). The
	// model is the endpoint's (its capability_models["books.dedup_review"],
	// else its text_model), not dedup.review_model.
	jobID, err := gatedValue(ctx, WriteSubmitReviewJob, embSubject(""), func() (string, error) {
		return de.llmParser.SubmitDedupReview(ctx, inputs, byIndexIDs)
	})
	if err != nil {
		return fmt.Errorf("submit dedup review job: %w", err)
	}
	subBatchCount := (len(inputs) + 24) / 25
	logger.InfoCtx(ctx, "dedup LLM review job submitted — ( pair(s), row(s))", "jobID", jobID, "inputs_count", len(inputs), "subBatchCount", subBatchCount)
	return nil
}

// ambiguousListPageSize is the keyset page size of listAmbiguousCandidates. One
// page is one heartbeat and one cancellation check, so it bounds the silent
// window of the listing however large the pending backlog is.
const ambiguousListPageSize = 500

// ambiguousListCap is the default bound on how many ambiguous candidates of one
// entity type a run considers, taking the most similar first. Engine.listCap
// overrides it (tests).
const ambiguousListCap = 10000

// listAmbiguousCandidates returns pending, non-manual embedding-layer
// candidates whose similarity falls inside [low, high], most similar first, at
// most the cap (ambiguousListCap by default) of them. It walks the backlog in
// keyset pages (ListCandidatesAfterID), calling heartbeat and checking ctx
// after each page. A page bounds the number of matching rows returned, not the
// number of rows scanned: ListCandidatesAfterID walks the non-matching pending
// rows in between, so the heartbeat cadence is per matching page.
func (de *Engine) listAmbiguousCandidates(ctx context.Context, entityType string, low, high float64, heartbeat func(string)) ([]database.DedupCandidate, error) {
	filter := database.CandidateFilter{
		EntityType:    entityType,
		Status:        "pending",
		Layer:         "embedding",
		MinSimilarity: &low,
		MaxSimilarity: &high,
	}
	var candidates []database.DedupCandidate
	var cursor int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := de.embedStore.ListCandidatesAfterID(filter, cursor, ambiguousListPageSize)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		// A manual candidate that pins a scanner embedding row keeps the
		// "embedding" layer, so the filter above can return it. The LLM review
		// can auto-merge what it reviews; a human asked to review this one
		// themselves. Dropped here, before the sort and cap, so a manual row
		// never takes one of the capped slots.
		for _, c := range page {
			if !database.IsManualCandidate(c) {
				candidates = append(candidates, c)
			}
		}
		cursor = page[len(page)-1].ID
		heartbeat(fmt.Sprintf("listing ambiguous %s candidates: %d so far", entityType, len(candidates)))
		if len(page) < ambiguousListPageSize {
			break
		}
	}
	// The whole matching window is read (it is narrow), then the most similar
	// are kept: this run is a paid per-pair external LLM batch that is further
	// capped by LLMMaxPairsPerRun, each run consumes from the top of the
	// similarity-sorted window, and later runs drain the rest. The cap must
	// come after the sort: pages arrive in ID order, not similarity order.
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidateSimilarity(candidates[i]) > candidateSimilarity(candidates[j])
	})
	limit := ambiguousListCap
	if de.listCap > 0 {
		limit = de.listCap
	}
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	return candidates, nil
}

func candidateSimilarity(c database.DedupCandidate) float64 {
	if c.Similarity == nil {
		return 0
	}
	return *c.Similarity
}

// buildPairInput enriches a stored candidate with entity details suitable for
// the LLM prompt. Returns false if either entity could not be loaded.
func (de *Engine) buildPairInput(index int, c database.DedupCandidate) (aitypes.DedupPairInput, bool) {
	input := aitypes.DedupPairInput{
		Index:      index,
		EntityType: c.EntityType,
	}
	if c.Similarity != nil {
		input.Similarity = *c.Similarity
	}

	switch c.EntityType {
	case "book":
		a, aOK := de.loadBookEntity(c.EntityAID)
		b, bOK := de.loadBookEntity(c.EntityBID)
		if !aOK || !bOK {
			return input, false
		}
		input.A = a
		input.B = b
	case "author":
		a, aOK := de.loadAuthorEntity(c.EntityAID)
		b, bOK := de.loadAuthorEntity(c.EntityBID)
		if !aOK || !bOK {
			return input, false
		}
		input.A = a
		input.B = b
	default:
		return input, false
	}
	return input, true
}

// loadBookEntity fetches a book and converts it into a DedupEntity. The caller
// may rely on ID always being populated when the second return value is true.
func (de *Engine) loadBookEntity(bookID string) (aitypes.DedupEntity, bool) {
	book, err := de.bookStore.GetBookByID(bookID)
	if err != nil || book == nil {
		return aitypes.DedupEntity{}, false
	}
	entity := aitypes.DedupEntity{ID: book.ID, Title: book.Title}
	if book.AuthorID != nil {
		if author, aerr := de.bookStore.GetAuthorByID(*book.AuthorID); aerr == nil && author != nil {
			entity.Author = author.Name
		}
	}
	if book.Narrator != nil {
		entity.Narrator = *book.Narrator
	}
	if book.ISBN13 != nil && *book.ISBN13 != "" {
		entity.ISBN = *book.ISBN13
	} else if book.ISBN10 != nil {
		entity.ISBN = *book.ISBN10
	}
	if book.ASIN != nil {
		entity.ASIN = *book.ASIN
	}
	return entity, true
}

// loadAuthorEntity fetches an author and converts it into a DedupEntity. The
// Title field carries the author name so the prompt treats both entity types
// uniformly.
func (de *Engine) loadAuthorEntity(entityID string) (aitypes.DedupEntity, bool) {
	id, err := strconv.Atoi(entityID)
	if err != nil {
		return aitypes.DedupEntity{}, false
	}
	author, err := de.bookStore.GetAuthorByID(id)
	if err != nil || author == nil {
		return aitypes.DedupEntity{}, false
	}
	return aitypes.DedupEntity{ID: entityID, Title: author.Name}, true
}

// ApplyVerdicts persists each LLM verdict via UpdateCandidateLLM
// and, when DedupLLMAutoMergeHighConfidence is enabled, fires an
// immediate merge for "duplicate" verdicts at confidence "high".
//
// Returns the number of verdicts successfully persisted (not the
// number of merges fired — that's logged separately) and the number skipped
// as stale.
//
// Only a candidate whose CURRENT status is "pending" is touched. The status is
// re-read per verdict, not taken from byIndex: that map is a snapshot built when
// the callback started, and both the owner (dismissing a pair while the batch
// ran) and this loop (marking a pair merged) change it. A dismissed or resolved
// candidate gets no verdict write and is never auto-merged — an LLM verdict
// must not override an owner decision. The same rule makes a replay of an
// already-applied batch a no-op for every candidate the first run resolved.
//
// Auto-merges via LLM verdict tag the surviving book with
// `dedup:merge-survivor:llm-auto` as a system tag so the user
// can later filter "things the LLM decided for me" and review
// them post-hoc. The LLM's reason string is recorded in the
// candidate's llm_reason column for audit trail.
//
// Errors are logged and skipped so one bad row doesn't abort
// the whole batch.
//
// Its writes are not gated (write_gate.go): it runs from the aijobs batch
// callback, after the run that submitted the batch has ended, so there is no
// run whose writer could admit them.
func (de *Engine) ApplyVerdicts(verdicts []aitypes.DedupPairVerdict, byIndex map[int]database.DedupCandidate) aitypes.ApplyVerdictsResult {
	applied := 0
	skippedStale := 0
	advised := 0
	autoMerged := 0
	refusedITunes := 0
	for _, v := range verdicts {
		snap, ok := byIndex[v.Index]
		if !ok {
			slog.Info("dedup LLM returned unknown index", "v", v.Index)
			continue
		}
		current, err := de.embedStore.GetCandidateByID(snap.ID)
		if err != nil || current == nil {
			// Deleted/purged since submission, or unreadable: never write a
			// verdict we cannot check against the current status.
			verdictLog.Warn("LLM verdict for candidate %d skipped: cannot re-read it (err=%v)", snap.ID, err)
			skippedStale++
			continue
		}
		if current.Status != "pending" {
			verdictLog.Info("LLM verdict for candidate %d skipped: status is %q, not pending", current.ID, current.Status)
			skippedStale++
			continue
		}
		candidate := *current
		verdict := "not_duplicate"
		if v.IsDuplicate {
			verdict = "duplicate"
		}
		reason := v.Reason
		if v.Confidence != "" {
			reason = fmt.Sprintf("[%s] %s", v.Confidence, reason)
		}
		// A human may have pinned the pair after the batch was submitted
		// (listAmbiguousCandidates only filters manual rows at submit time,
		// and a batch can run for hours). A pinned row gets neither the
		// verdict write (it would rewrite Layer to "llm") nor a merge; the
		// verdict is kept as advice for the reviewer instead (owner decision
		// 2026-09-26), which changes no status, band, score or layer.
		if database.IsManualCandidate(candidate) {
			if de.recordLLMAdvice(candidate.ID, verdict, reason) {
				advised++
			} else {
				skippedStale++
			}
			continue
		}
		if err := de.embedStore.UpdateCandidateLLM(candidate.ID, verdict, reason); err != nil {
			// The store re-checks under the pin's own lock, so a pin or a
			// human verdict landing since the re-read above ends up here.
			if errors.Is(err, database.ErrManualCandidateProtected) {
				if de.recordLLMAdvice(candidate.ID, verdict, reason) {
					advised++
				} else {
					skippedStale++
				}
				continue
			}
			if errors.Is(err, database.ErrCandidateStatusChanged) {
				verdictLog.Info("LLM verdict for candidate %d skipped at write time: %v", candidate.ID, err)
				skippedStale++
				continue
			}
			verdictLog.Error("LLM verdict for candidate %d could not be written: %v", candidate.ID, err)
			continue
		}
		applied++

		// Auto-merge path (opt-in, book candidates only, high
		// confidence only). Author candidates are NOT auto-merged
		// — author merges are structural and user-visible enough
		// that we require manual confirmation regardless of
		// confidence.
		if !config.AppConfig.Dedup.LLMAutoMergeHighConfidence {
			continue
		}
		if candidate.EntityType != "book" {
			continue
		}
		if !v.IsDuplicate {
			continue
		}
		if !strings.EqualFold(v.Confidence, "high") {
			continue
		}
		if de.mergeService == nil || de.embedStore == nil || de.bookStore == nil {
			slog.Info("dedup LLM auto-merge skipped for candidate — merge service or undo journal unavailable", "candidate", candidate.ID)
			continue
		}

		// Soft-deleted pre-check (mirrors autoMergeCertain): a batch can carry
		// two verdicts that share a book — e.g. (A,B) then (B,C). Once (A,B)
		// merges and soft-deletes B, re-merging (B,C) would double-merge an
		// already-merged-away book and can leave two live primaries in one
		// version group. GetBookByID does NOT filter soft-deleted rows, so
		// check the flag explicitly and skip the pair if either side is gone.
		bookA, errA := de.bookStore.GetBookByID(candidate.EntityAID)
		bookB, errB := de.bookStore.GetBookByID(candidate.EntityBID)
		if errA != nil || errB != nil || bookA == nil || bookB == nil {
			slog.Info("dedup LLM auto-merge skipped — could not load both books", "candidate", candidate.ID, "errA", errA, "errB", errB)
			continue
		}
		if bookSoftDeleted(bookA) || bookSoftDeleted(bookB) {
			slog.Info("dedup LLM auto-merge skipped — a side was already soft-deleted (merged away earlier in this batch)", "candidate", candidate.ID, "a", candidate.EntityAID, "b", candidate.EntityBID)
			continue
		}
		// Review-queue-only pairs (same cleaned path, or pinned by a human)
		// are never merged by an LLM verdict, however confident. Re-read the
		// row now rather than trusting `candidate`: the book loads above take
		// time, and a pin can land after the verdict write. See
		// automated_guard.go.
		if why, refused := RecheckAutomatedMerge(de.embedStore, candidate.ID, "pending", bookA, bookB); refused {
			verdictLog.Info("LLM auto-merge for candidate %d (%s, %s) skipped: %s", candidate.ID, candidate.EntityAID, candidate.EntityBID, why)
			continue
		}

		// The model judged titles and metadata. Books whose audio says they
		// differ keep the verdict and wait for a person.
		if why := de.audioAgainstMerge(bookA, bookB); why != "" {
			verdictLog.Info("LLM auto-merge for candidate %d (%s, %s) skipped: %s", candidate.ID, candidate.EntityAID, candidate.EntityBID, why)
			continue
		}

		// Journaled (DA-02): this merge fires straight off an LLM verdict with
		// no human in the loop, so it needs an undo key at least as much as the
		// merges a reviewer dispatches by hand. MergeJournaled writes the entry
		// BEFORE merging and refuses the merge if it cannot.
		result, _, mergeErr := de.MergeJournaled(
			candidate.ID,
			candidate.EntityAID,
			candidate.EntityBID,
			"", // auto-pick primary via bookIsBetter
			"dedup:merge-survivor:llm-auto",
		)
		if errors.Is(mergeErr, merge.ErrITunesProtected) {
			refusedITunes++
			slog.Warn("dedup LLM auto-merge refused: a book has a file under the active iTunes library", "candidateID", candidate.ID, "entityAID", candidate.EntityAID, "entityBID", candidate.EntityBID, "err", mergeErr)
			continue
		}
		if mergeErr != nil {
			slog.Error("dedup LLM auto-merge failed for candidate ( + )", "candidateID", candidate.ID, "entityAID", candidate.EntityAID, "entityBID", candidate.EntityBID, "mergeErr", mergeErr)
			continue
		}

		// Clean up residual pending candidates that referenced the merged-away
		// loser so they don't drift into the stale-candidate backlog (mirrors
		// autoMergeCertain). The loser is whichever side did NOT win.
		if result != nil && result.PrimaryID != "" {
			loserID := candidate.EntityAID
			if loserID == result.PrimaryID {
				loserID = candidate.EntityBID
			}
			de.CleanupCandidatesAfterMerge([]string{loserID})
		}

		// Mark candidate as merged in the dedup store so it
		// drops off the pending/review tab.
		if err := de.embedStore.UpdateCandidateStatus(candidate.ID, "merged"); err != nil {
			slog.Error("dedup failed to mark candidate merged", "candidate", candidate.ID, "err", err)
		}

		// Tag the surviving book with the auto-merge provenance.
		// The tag carries the "llm-auto" suffix so users can
		// filter "merged by the LLM at high confidence" separately
		// from hand-merges and other auto-merge sources.
		if result != nil && result.PrimaryID != "" {
			if tagErr := database.EnsureSingletonBookTag(
				de.bookStore,
				result.PrimaryID,
				"dedup:merge-survivor",
				"dedup:merge-survivor:llm-auto",
				"system",
			); tagErr != nil {
				slog.Error("dedup failed to tag auto-merged survivor", "result", result.PrimaryID, "tagErr", tagErr)
			}
		}

		autoMerged++
		slog.Info("dedup LLM auto-merged candidate ( + ) — reason", "candidateID", candidate.ID, "entityAID", candidate.EntityAID, "entityBID", candidate.EntityBID, "reason", reason)
	}
	if refusedITunes > 0 {
		slog.Warn("dedup LLM auto-merge refused pair(s) with a file under the active iTunes library", "refused", refusedITunes)
	}
	if autoMerged > 0 {
		slog.Info("dedup LLM auto-merge fired on high-confidence pair(s)", "autoMerged", autoMerged)
	}
	if advised > 0 {
		verdictLog.Info("LLM verdicts recorded as advice on %d pinned candidate(s)", advised)
	}
	return aitypes.ApplyVerdictsResult{Applied: applied, SkippedStale: skippedStale, Advised: advised}
}

// recordLLMAdvice stores an LLM verdict on a pinned (manual) candidate as
// advice (database.EmbeddingStore.RecordCandidateLLMAdvice). It never touches
// the row's status, band, score or layer and never merges. It reports whether
// the advice was written; a row a human decided or unpinned since the re-read
// is left alone and reported as not written.
func (de *Engine) recordLLMAdvice(id int64, verdict, reason string) bool {
	err := de.embedStore.RecordCandidateLLMAdvice(id, verdict, reason)
	switch {
	case err == nil:
		verdictLog.Info("LLM verdict for pinned candidate %d recorded as advice only", id)
		return true
	case errors.Is(err, database.ErrCandidateStatusChanged), errors.Is(err, database.ErrCandidateNotManual):
		verdictLog.Info("LLM advice for candidate %d skipped at write time: %v", id, err)
	default:
		verdictLog.Error("LLM advice for candidate %d could not be written: %v", id, err)
	}
	return false
}

var verdictLog = logger.New("dedup.llm-verdict")

// levenshteinDistance measures the edit distance between two strings in RUNES,
// preserving case.
//
// It is a thin alias for matcher.LevenshteinDistanceCaseSensitive and exists
// only so the call sites in this package read unchanged. This package used to
// carry its own BYTE-indexed copy: it charged 2 edits for "José"/"Jose" and 3
// for inserting one character into "東京", which made
// normalizedLevenshteinSimilarity divide a byte count by a rune count and
// understate the metadata-fuzzy dedup signal for every non-Latin title and
// author. See matcher.LevenshteinDistanceCaseSensitive for the full note.
func levenshteinDistance(a, b string) int {
	return matcher.LevenshteinDistanceCaseSensitive(a, b)
}

// normalizeTitle lowercases, trims whitespace, and collapses internal whitespace.
// normalizeTitleRe matches anything that isn't alphanumeric or whitespace —
// used to strip punctuation so "Foo: The Bar" and "Foo The Bar" collapse to
// the same normalized form.
var normalizeTitleRe = regexp.MustCompile(`[^\p{L}\p{N}\s]+`)

// normalizeTitleQuoteStripper matches apostrophes / single quotes / smart
// quotes — characters that should be stripped to *nothing* rather than a
// space so "Ender's Game" becomes "enders game" instead of "ender s game".
var normalizeTitleQuoteStripper = regexp.MustCompile("[\u0027\u2018\u2019\u201C\u201D\"]")

// normalizeTitle folds a title to the canonical form used across the dedup
// engine's exact-match layer. It is deliberately aggressive:
//
//   - lowercase
//   - "&" and "+" fold to " and " so "Foundation & Empire" matches
//     "Foundation and Empire"
//   - all non-alphanumeric characters (punctuation, smart quotes, em-dashes)
//     are stripped
//   - leading articles ("the", "a", "an") are dropped so "The Hobbit"
//     matches "Hobbit"
//   - multiple whitespace runs collapse to a single space
//
// These transforms mirror what a human naturally ignores when deciding if
// two titles are "the same book". They are applied uniformly on both sides
// of any title comparison so the folding never produces false positives on
// its own — the caller still has to decide how close is close enough.
// NormalizeTitle is normalizeTitle for callers outside the package that must
// fold titles exactly as dedup does (itunes.clone-into-library's
// already-in-library check), so the two never drift apart.
func NormalizeTitle(title string) string { return normalizeTitle(title) }

func normalizeTitle(title string) string {
	title = strings.ToLower(strings.TrimSpace(title))

	// Strip quotes and apostrophes to *nothing* first, so "Ender's Game"
	// collapses to "enders game" instead of "ender s game". This has to
	// happen before the general punctuation pass because that one
	// replaces with a space.
	title = normalizeTitleQuoteStripper.ReplaceAllString(title, "")

	// Fold ampersands / plus signs to the word "and" BEFORE stripping
	// punctuation, otherwise the regex would eat the "&" and leave the
	// words around it glued together ("Foo & Bar" -> "foo  bar", which
	// normalizes the same as "Foo Bar" and loses the conjunction).
	title = strings.ReplaceAll(title, "&", " and ")
	title = strings.ReplaceAll(title, "+", " and ")

	// Strip everything else that isn't a letter, digit, or whitespace —
	// colons, dashes, parens, etc. all get replaced with a space so the
	// words on either side don't glue together.
	title = normalizeTitleRe.ReplaceAllString(title, " ")

	// Collapse whitespace runs to a single space.
	title = strings.Join(strings.Fields(title), " ")

	// Drop a leading article. Only a leading one — "A Game of Thrones"
	// should match "Game of Thrones" but "Go Set a Watchman" must not
	// turn into "Go Set Watchman".
	for _, article := range []string{"the ", "a ", "an "} {
		if strings.HasPrefix(title, article) {
			title = title[len(article):]
			break
		}
	}

	return title
}

// allNormalizedTitleForms returns the set of normalized title strings
// for a book — its primary title plus every alternative title stored
// in book_alternative_titles. Alt titles let users encode variants
// the normalizer can't auto-derive: manga romaji vs translated
// English, rebrands where the title changed entirely, subtitle
// reorderings, etc. The exact-match Layer uses this set to answer
// "does ANY form of book A match ANY form of book B" — a single
// user-entered alt title can rescue a previously-missed duplicate.
//
// Errors from the alt-title lookup are swallowed and logged — if
// the alt-title store is unavailable we fall back to primary-only
// matching, which is the pre-alt-titles behavior.
func (de *Engine) allNormalizedTitleForms(book *database.Book) []string {
	forms := []string{normalizeTitle(book.Title)}
	seen := map[string]struct{}{forms[0]: {}}
	if de.bookStore != nil {
		if alts, err := de.bookStore.GetBookAlternativeTitles(book.ID); err == nil {
			for _, alt := range alts {
				norm := normalizeTitle(alt.Title)
				if norm == "" {
					continue
				}
				if _, dup := seen[norm]; dup {
					continue
				}
				seen[norm] = struct{}{}
				forms = append(forms, norm)
			}
		} else {
			slog.Info("dedup alt title lookup for", "book", book.ID, "err", err)
		}
	}
	return forms
}

// minLevenshteinBetweenForms returns the minimum Levenshtein distance
// between any pair of strings drawn one from each input slice. Used by
// checkExactTitle to find the closest match across primary + alt title
// forms of two books. With typical N, M of 1-5 the O(N*M) nested loop
// is trivially fast and much simpler than any clever early-exit.
func minLevenshteinBetweenForms(a, b []string) int {
	if len(a) == 0 || len(b) == 0 {
		return 1 << 30
	}
	minDist := 1 << 30
	for _, x := range a {
		for _, y := range b {
			d := titleEdits(x, y)
			if d < minDist {
				minDist = d
				if minDist == 0 {
					return 0
				}
			}
		}
	}
	return minDist
}

// acoustidEmitShardCount is the number of independent mutex/map shards the
// full-scan emit() uses to track which canonical pair keys it has already
// handled. 16 keeps lock contention negligible under a runtime.NumCPU()
// worker pool while staying small enough that the final count() scan is
// trivial.
const acoustidEmitShardCount = 16

// acoustidEmitShard is one bucket of the sharded "already handled this pair"
// set: a mutex guarding its own map. A canonical pair key always hashes to
// the same shard, so all operations on a given pair serialize on one mutex.
type acoustidEmitShard struct {
	mu      sync.Mutex
	handled map[string]struct{}
}

// acoustidEmitShards replaces the single global emit() mutex (CONC-3). It
// shards the per-pair check-then-set across acoustidEmitShardCount mutexes so
// the NumCPU worker pool no longer serializes behind one lock, while
// preserving the invariant that matters: because the SAME canonical pair key
// always hashes (FNV-1a) to the SAME shard, two workers can never both
// observe a pair as unhandled and both emit it. Distinct pairs on different
// shards proceed in parallel; distinct pairs that collide on a shard still
// each get their own map entry, so no emission is ever lost.
type acoustidEmitShards [acoustidEmitShardCount]acoustidEmitShard

// newAcoustidEmitShards returns a ready-to-use shard set with every bucket's
// map initialized.
func newAcoustidEmitShards() *acoustidEmitShards {
	s := &acoustidEmitShards{}
	for i := range s {
		s[i].handled = make(map[string]struct{})
	}
	return s
}

// fnv1aStr is an allocation-free FNV-1a hash of s, used to pick a pair's
// shard. Same string always maps to the same shard.
func fnv1aStr(s string) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	h := uint32(offset32)
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= prime32
	}
	return h
}

// shardFor returns the shard that owns key. The same key always resolves to
// the same shard, which is what makes mark()'s check-then-set atomic per pair.
func (s *acoustidEmitShards) shardFor(key string) *acoustidEmitShard {
	return &s[fnv1aStr(key)%acoustidEmitShardCount]
}

// mark records key as handled and returns true ONLY the first time it is
// called for that key (across all goroutines). The check-then-insert runs
// under the key's shard mutex, so two workers can never both see the key as
// unhandled — this is the per-pair check-then-set atomicity the CONC-3
// comment mandates, now scoped to one shard instead of a global lock. It
// touches only in-memory map state (never a store write), so holding the
// shard mutex across it is safe; callers perform any store write AFTER mark()
// returns and the shard lock is released.
func (s *acoustidEmitShards) mark(key string) bool {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if _, ok := sh.handled[key]; ok {
		return false
	}
	sh.handled[key] = struct{}{}
	return true
}

// count returns the total number of distinct handled pair keys across all
// shards (for the completion log's emitted_count).
func (s *acoustidEmitShards) count() int {
	n := 0
	for i := range s {
		s[i].mu.Lock()
		n += len(s[i].handled)
		s[i].mu.Unlock()
	}
	return n
}

// AcoustIDScan walks all primary books, extracts their stored acoustic
// fingerprint segments, and emits DedupCandidate rows (layer="acoustid")
// for any two books whose audio content matches.
//
// Per-pair deduplication is enforced via a canonical pair key so the scan
// never emits (A,B) and (B,A) as separate candidates, regardless of which
// segment triggered the match.
//
// Matching strategy per segment:
//  1. Exact: O(1) index lookup. Similarity = 1.0.
//  2. Fuzzy: Hamming distance scan. Similarity = actual bit-agreement fraction.
//
// The scan skips books whose files have no fingerprints yet (not yet backfilled).
// Progress callback receives (done, total) book counts.
func (de *Engine) AcoustIDScan(ctx context.Context, progress func(done, total int)) error {
	books, err := de.getAllBooks()
	if err != nil {
		return fmt.Errorf("acoustid scan: get all books: %w", err)
	}
	// booksByID must hold *database.Book (bookForIdentifierGate below feeds
	// identifiersConflict, and the fallback path returns full Books from
	// GetBookByID), so each BookCore is converted once here via ToBook() — a
	// lossless read-only projection (identifiersConflict only reads
	// ISBN10/13/ASIN, all Core-safe).
	booksByID := make(map[string]*database.Book, len(books))
	for i := range books {
		full := books[i].ToBook()
		booksByID[books[i].ID] = &full
	}

	boilerplateBookCache := make(map[string]bool, len(books))
	for _, b := range books {
		boilerplateBookCache[b.ID] = isBoilerplateTitle(b.Title)
	}

	// CONC-3 (docs/audits/2026-07-05-concurrency-single-threaded-hotspots.md):
	// This per-book loop is embarrassingly parallel — each book's LSH lookup
	// + Tier-1 segment walk only reads that book's own files — and runs on a
	// runtime.NumCPU() worker pool via taskkit.RunItems below. It used to
	// funnel every emit() through ONE global mutex (which also held that lock
	// across the fallback GetBookByID/GetBookFiles store reads), so one
	// straggling store read stalled every worker. That single lock is now
	// split two ways:
	//
	//  1. Per-pair "already handled" state lives in emitShards: the canonical
	//     pair key is hashed (FNV-1a) to one of acoustidEmitShardCount shard
	//     mutexes, and emitShards.mark(key) does the check-then-set under that
	//     one shard's lock. Because the SAME pair always hashes to the SAME
	//     shard, the check-then-set stays atomic per pair — two workers can
	//     never both see a pair as unhandled and both upsert it — which is the
	//     exact invariant the old global lock guaranteed, now without
	//     serializing unrelated pairs.
	//  2. Per-book caches (booksByID, boilerplateBookCache, parentDirCache)
	//     move behind bookCacheMu, a small dedicated mutex used only inside the
	//     three gate helpers. Crucially their fallback store reads run OUTSIDE
	//     any lock (double-checked: read cache under bookCacheMu, miss ⇒ unlock
	//     ⇒ store read ⇒ relock ⇒ recheck-then-store), so no store read ever
	//     executes under a pair-shard lock (PR #1855: never hold a lock across
	//     a Pebble commit). A duplicate concurrent fetch of the same book is
	//     acceptable — the reads are idempotent and the results deterministic.
	//
	// The three gates (boilerplate, identifier-conflict, same-directory) are
	// deterministic pure functions of the two books' immutable-during-scan
	// data, so emit() evaluates them BEFORE claiming the shard. Only the
	// mark() check-then-set needs per-pair atomicity; evaluating the gates
	// first changes nothing observable (a repeat emit of an already-handled
	// pair just does a few extra cache-hit reads before mark() returns false).
	// This is a deliberate deviation from a literal "gates inside the lock"
	// reading: it is the only arrangement that keeps the lazy store fallbacks
	// while honoring "no store read under a pair-shard lock".
	//
	// identifierGateDrops is an atomic counter (workers increment it
	// concurrently from the conflict path).
	var bookCacheMu sync.Mutex
	// isBoilerplateBook reads/fills boilerplateBookCache under bookCacheMu; on
	// a miss it does its GetBookByID fallback with NO lock held (the store read
	// is only reachable for LSH-returned books outside the pre-seeded scan
	// slice), then recheck-then-stores. Never called under a pair-shard lock.
	isBoilerplateBook := func(bookID string) bool {
		bookCacheMu.Lock()
		if blocked, ok := boilerplateBookCache[bookID]; ok {
			bookCacheMu.Unlock()
			return blocked
		}
		bookCacheMu.Unlock()

		book, err := de.bookStore.GetBookByID(bookID)
		if err != nil {
			logger.WarnCtx(ctx, "dedup: isBoilerplateBook fallback GetBookByID failed", "book_id", bookID, "err", err)
		}
		blocked := err == nil && book != nil && isBoilerplateTitle(book.Title)

		bookCacheMu.Lock()
		if existing, ok := boilerplateBookCache[bookID]; ok {
			bookCacheMu.Unlock()
			return existing
		}
		boilerplateBookCache[bookID] = blocked
		bookCacheMu.Unlock()
		return blocked
	}

	// emitShards tracks canonical pair keys we've already handled this run so
	// we never call UpsertCandidate more than once for the same pair (can
	// happen when two books share several segments, and — since A's worker
	// emits (A,B) while B's worker emits (B,A) — from two workers at once).
	// Sharded by pair-key hash; see the CONC-3 comment above.
	emitShards := newAcoustidEmitShards()
	pairKey := func(a, b string) string {
		if a > b {
			a, b = b, a
		}
		return a + ":" + b
	}

	// Per-book parent-directory cache so we don't fetch BookFiles twice per
	// comparison. Empty string = unknown / no files / different parents.
	// Guarded by bookCacheMu: populated both by the per-book priming step in
	// the RunItems callback below and lazily inside parentDirForBook. Like the
	// other two gate helpers, its GetBookFiles fallback runs with NO lock held.
	parentDirCache := make(map[string]string)
	parentDirForBook := func(bookID string) string {
		bookCacheMu.Lock()
		if v, ok := parentDirCache[bookID]; ok {
			bookCacheMu.Unlock()
			return v
		}
		bookCacheMu.Unlock()

		bfs, err := de.bookStore.GetBookFiles(bookID)
		result := ""
		if err == nil && len(bfs) > 0 {
			dir := filepath.Dir(bfs[0].FilePath)
			result = dir
			for _, bf := range bfs[1:] {
				if filepath.Dir(bf.FilePath) != dir {
					result = ""
					break
				}
			}
		}

		bookCacheMu.Lock()
		if v, ok := parentDirCache[bookID]; ok {
			bookCacheMu.Unlock()
			return v
		}
		parentDirCache[bookID] = result
		bookCacheMu.Unlock()
		return result
	}

	var identifierGateDrops atomic.Int64
	// bookForIdentifierGate reads booksByID under bookCacheMu; on a miss it
	// does its GetBookByID fallback with NO lock held. A book the fallback
	// cannot fetch (err or nil) yields nil — and identifiersConflict(nil, x)
	// is false, so an un-fetchable book never blocks emission (conservative,
	// unchanged). Never called under a pair-shard lock.
	bookForIdentifierGate := func(bookID string) *database.Book {
		bookCacheMu.Lock()
		if b := booksByID[bookID]; b != nil {
			bookCacheMu.Unlock()
			return b
		}
		bookCacheMu.Unlock()

		b, err := de.bookStore.GetBookByID(bookID)
		if err != nil || b == nil {
			return nil
		}

		bookCacheMu.Lock()
		if existing := booksByID[bookID]; existing != nil {
			bookCacheMu.Unlock()
			return existing
		}
		booksByID[bookID] = b
		bookCacheMu.Unlock()
		return b
	}
	// emit evaluates the three deterministic gates first (their fallbacks are
	// safe under bookCacheMu with store reads unlocked), then claims the pair
	// once via emitShards.mark(). The store upsert runs AFTER mark() returns
	// and its shard lock is released — mark-before-upsert means a claimed pair
	// is never retried, so no lock is ever held across the candidate write.
	emit := func(bookAID, bookBID string, sim float64) {
		if isBoilerplateBook(bookAID) || isBoilerplateBook(bookBID) {
			return
		}
		key := pairKey(bookAID, bookBID)

		if identifiersRuleOut(bookForIdentifierGate(bookAID), bookForIdentifierGate(bookBID)) {
			// Claim the pair once (so it is counted once and never retried),
			// but never upsert a conflicting pair.
			if emitShards.mark(key) {
				identifierGateDrops.Add(1)
			}
			return
		}
		// Suppress when both books' files live in the same directory: those
		// are chapter/part files of one multi-file book, not duplicates.
		// The scanner's split-book detection (PR #1167) prevents this for
		// new imports, but the library has thousands of pre-PR splits that
		// would otherwise be flagged as 100% AcoustID matches just because
		// their fingerprint segments happen to overlap. Deliberately NOT
		// marked (matches the pre-sharding scan): parentDirForBook returns ""
		// (unknown) on any fetch miss, and unknown never suppresses.
		if dirA := parentDirForBook(bookAID); dirA != "" {
			if dirB := parentDirForBook(bookBID); dirB == dirA {
				return
			}
		}
		// Real candidate: claim once, then upsert with no lock held.
		if !emitShards.mark(key) {
			return
		}
		if err := de.upsertCandidateWithLiveLabel(ctx, database.DedupCandidate{
			EntityType: "book",
			EntityAID:  bookAID,
			EntityBID:  bookBID,
			Layer:      "acoustid",
			Similarity: &sim,
			Status:     "pending",
		}); err != nil {
			logger.InfoCtx(ctx, "[dedup] acoustid scan upsert candidate (, )", "bookAID", bookAID, "bookBID", bookBID, "err", err)
		}
	}

	total := len(books)
	err = taskkit.RunItems(ctx, &progressCallbackReporter{progress: progress}, books,
		func(_ context.Context, book database.BookCore) error {
			files, err := de.bookStore.GetBookFiles(book.ID)
			if err != nil {
				logger.InfoCtx(ctx, "[dedup] acoustid scan get files for", "book", book.ID, "err", err)
				return nil
			}

			// Prime cache for this book (avoids the duplicate GetBookFiles
			// inside parentDirForBook when emit is called for this side).
			// Pure in-memory (files already fetched above) — cheap even
			// though every worker takes bookCacheMu once per book.
			bookCacheMu.Lock()
			if _, cached := parentDirCache[book.ID]; !cached {
				if len(files) == 0 {
					parentDirCache[book.ID] = ""
				} else {
					dir := filepath.Dir(files[0].FilePath)
					ok := true
					for _, bf := range files[1:] {
						if filepath.Dir(bf.FilePath) != dir {
							ok = false
							break
						}
					}
					if ok {
						parentDirCache[book.ID] = dir
					} else {
						parentDirCache[book.ID] = ""
					}
				}
			}
			bookCacheMu.Unlock()

			// LSH-backed candidate lookup is optional — only PebbleStore
			// implements it. SQLite/mock stores skip this path and fall
			// through to the segment walk below.
			//
			// Resolved through the decorator chain rather than with a bare
			// inline assertion. de.bookStore is bare today so both spellings
			// agree; see resolveLSHCandidateStore for why the inline one is a
			// trap regardless.
			lshStore := resolveLSHCandidateStore(de.bookStore)

			for _, f := range files {
				if isBoilerplateTitle(f.Title) {
					continue
				}
				// Skip files whose fingerprint duration is below the minimum — these
				// are typically short publisher jingles or intro clips that appear on
				// many unrelated books and produce false-positive pairs.
				if knownShortFingerprintFile(f) {
					continue
				}
				// Tier-0: whole-file LSH candidate set + Hamming refine.
				// Sub-linear via the fpidx: secondary index, so it runs
				// unconditionally (index caps candidates, so work is bounded).
				// Legacy-era prints (AcoustIDFPVersion 0) are misdecoded
				// bytes: missing evidence, never a candidate source.
				if lshStore != nil && len(f.AcoustIDFingerprint) > 0 && f.HasCurrentPrint() {
					cands, _ := lshStore.LookupAcoustIDCandidates(f.AcoustIDFingerprint, 200)
					for _, candID := range cands {
						if candID == f.ID {
							continue
						}
						cand, _ := lshStore.GetBookFileByID("", candID)
						// A retired row is a version that left the library: the probe still
						// returns it, and its BookID is the holder, so pairing it would
						// propose a merge of the holder with content already merged into it.
						if cand == nil || cand.Retired || cand.BookID == book.ID || len(cand.AcoustIDFingerprint) == 0 ||
							!cand.HasCurrentPrint() || isBoilerplateTitle(cand.Title) {
							continue
						}
						sim, simErr := fingerprint.WholeFileSimilarity(f.AcoustIDFingerprint, cand.AcoustIDFingerprint)
						if simErr != nil {
							continue
						}
						if sim >= fingerprint.FuzzyMinSimilarity {
							emit(book.ID, cand.BookID, sim)
						}
					}
				}

				// Tier-1 (exact) and Tier-2 (legacy fuzzy walk) over seg
				// strings — still useful for rows that haven't been
				// re-fingerprinted to whole-file yet (no AcoustIDFingerprint).
				segs := []string{
					f.AcoustIDSeg0, f.AcoustIDSeg1, f.AcoustIDSeg2,
					f.AcoustIDSeg3, f.AcoustIDSeg4, f.AcoustIDSeg5,
					f.AcoustIDSeg6,
				}
				for _, seg := range segs {
					if seg == "" {
						continue
					}
					// Reject degenerate fingerprints (e.g. "AQAAAA" sentinel
					// from a failed ffmpeg seek). They'd otherwise match every
					// other book carrying the same sentinel at similarity 1.0.
					// The writer now drops these, but old rows in production
					// still need this guard until reset-and-rescan clears them.
					if !fingerprint.IsUsefulFingerprint(seg) {
						continue
					}

					// Tier 1: exact match (O(1) via Pebble book_file_acoustid: index).
					exactHit, _ := de.bookStore.GetBookFileByAcoustID(seg)
					// GetBookFileByAcoustID already answers nil for a retired-only
					// identity; the Retired test keeps this site correct on a store
					// that does not filter.
					if exactHit != nil && !exactHit.Retired && exactHit.BookID != book.ID {
						if isBoilerplateTitle(exactHit.Title) {
							continue
						}
						emit(book.ID, exactHit.BookID, 1.0)
						continue
					}

				}
			}
			return nil
		},
		taskkit.ItemsOptions{Concurrency: runtime.NumCPU()},
	)
	if err != nil {
		return err
	}

	logger.InfoCtx(ctx, "[dedup] acoustid scan complete books scanned, candidate pair(s) emitted",
		"total", total,
		"emitted_count", emitShards.count(),
		"identifier_gate_dropped_count", identifierGateDrops.Load())
	return nil
}

func knownShortFingerprintFile(f database.BookFile) bool {
	return f.AcoustIDFingerprintDurationSec > 0 &&
		f.AcoustIDFingerprintDurationSec < minFingerprintMatchSeconds
}

// derefStr is defined in audiobook_service.go

// BookSignatureScan walks all primary books and emits dedup_candidates based
// on book-level fingerprint similarity (layer: "book_signature"). Books are
// compared pairwise using BookSignatureSimilarityMasked (falls back to
// BookSignatureSimilarity when neither book has a mask); pairs exceeding
// FuzzyMinSimilarity (0.80) are emitted as candidates.
//
// Pairs with fewer than 512 overlapping words (due to partial sig masks) are
// skipped — not enough data for a reliable comparison.
//
// Skips books that don't have a synthesized book_sig_v1 yet (not backfilled).
// Progress callback receives (done, total) book counts.
func (de *Engine) BookSignatureScan(ctx context.Context, progress func(done, total int)) error {
	// getAllPrimaryBooksWithFullFields, not getAllBooks: this scan filters on
	// BookSigV1 below, which getAllBooks's memdb-backed source strips to nil
	// under the production default (see that method's doc comment).
	books, err := de.getAllPrimaryBooksWithFullFields()
	if err != nil {
		return fmt.Errorf("book signature scan: get all books: %w", err)
	}

	// Filter to books that have a book signature
	var booksWithSig []database.Book
	for _, b := range books {
		// Only current-era signatures: a legacy one (built from misdecoded
		// prints) is missing evidence, not a comparable signature.
		if b.HasCurrentBookSig() {
			booksWithSig = append(booksWithSig, b)
		}
	}

	// CONC-1 (docs/audits/2026-07-05-concurrency-single-threaded-hotspots.md):
	// This is an O(n²) pairwise scan and was previously a single-threaded loop
	// that pinned one core for hours on a full library. The per-pair work is
	// pure CPU (masked Hamming compare over in-memory signatures — no DB reads
	// in the inner loop), so we shard the OUTER loop (index i) across a bounded
	// worker pool sized to runtime.NumCPU() via taskkit.RunItems.
	//
	// Correctness: the triangular i<j loop still visits each unordered pair
	// exactly once (worker for i only looks at j>i), so sharding cannot create
	// duplicate or missing pairs. The only shared mutable state is the `emitted`
	// map and the DB write inside emit(); both are serialized under emitMu below
	// so the parallel pass emits the exact same candidate set as the serial one.
	emitted := make(map[string]struct{})
	var emitMu sync.Mutex
	pairKey := func(a, b string) string {
		if a > b {
			a, b = b, a
		}
		return a + ":" + b
	}

	// emit is called concurrently from multiple shard workers. The whole body
	// (map read-check-then-write + upsertCandidateWithLiveLabel DB write) runs
	// under emitMu so neither the `emitted` map nor the candidate store races.
	// Emits are rare (only sim>=FuzzyMinSimilarity pairs), so this lock is not
	// on the hot path — the parallelized work is the CPU-bound comparison above.
	emit := func(bookAID, bookBID string, sim float64) {
		emitMu.Lock()
		defer emitMu.Unlock()
		key := pairKey(bookAID, bookBID)
		if _, already := emitted[key]; already {
			return
		}
		emitted[key] = struct{}{}
		if err := de.upsertCandidateWithLiveLabel(ctx, database.DedupCandidate{
			EntityType: "book",
			EntityAID:  bookAID,
			EntityBID:  bookBID,
			Layer:      "book_signature",
			Similarity: &sim,
			Status:     "pending",
		}); err != nil {
			logger.InfoCtx(ctx, "[dedup] book signature scan upsert candidate (, )", "bookAID", bookAID, "bookBID", bookBID, "err", err)
		}
	}

	total := len(booksWithSig)

	// scanOuter runs the inner j-loop for a single outer index i (each unordered
	// pair (i,j) with j>i visited once). Pure-CPU; the only side effect is emit().
	scanOuter := func(i int) {
		bookA := booksWithSig[i]
		sigA := *bookA.BookSigV1
		maskA := ""
		if bookA.BookSigV1Mask != nil {
			maskA = *bookA.BookSigV1Mask
		}
		for j := i + 1; j < len(booksWithSig); j++ {
			bookB := booksWithSig[j]
			sigB := *bookB.BookSigV1
			maskB := ""
			if bookB.BookSigV1Mask != nil {
				maskB = *bookB.BookSigV1Mask
			}

			sim, overlap, err := fingerprint.BookSignatureSimilarityMasked(sigA, sigB, maskA, maskB)
			if err != nil {
				logger.InfoCtx(ctx, "[dedup] book signature scan compare vs", "bookA", bookA.ID, "bookB", bookB.ID, "err", err)
				continue
			}
			// Skip pairs with insufficient overlap (partial sigs with non-overlapping missing sections).
			const minOverlapWords = 512
			if overlap < minOverlapWords {
				logger.InfoCtx(ctx, "[dedup] book signature scan skip vs (overlap < )", "bookA", bookA.ID, "bookB", bookB.ID, "overlap", overlap, "minOverlapWords", minOverlapWords)
				continue
			}

			if sim >= fingerprint.FuzzyMinSimilarity {
				emit(bookA.ID, bookB.ID, sim)
			}
		}
	}

	// Shard the outer index across a pool sized to NumCPU. RunItems polls
	// ctx.Done() between items and drives the progress adapter's UpdateProgress
	// once per completed shard, preserving the original progress(done,total)
	// callback (see progressCallbackReporter — mutex-serialized counter, no
	// lost updates, serialized invocation for the non-thread-safe callback).
	indices := make([]int, total)
	for i := range indices {
		indices[i] = i
	}
	err = taskkit.RunItems(ctx, &progressCallbackReporter{progress: progress}, indices,
		func(_ context.Context, i int) error {
			scanOuter(i)
			return nil
		},
		taskkit.ItemsOptions{Concurrency: runtime.NumCPU()},
	)
	if err != nil {
		return err
	}

	logger.InfoCtx(ctx, "[dedup] book signature scan complete books scanned, candidate pair(s) emitted", "total", total, "emitted_count", len(emitted))
	return nil
}

// progressCallbackReporter adapts BookSignatureScan's plain progress(done,total)
// callback to the taskkit.Reporter interface so the scan can drive
// taskkit.RunItems without changing its public signature. RunItems only calls
// UpdateProgress and SetCurrentItem; the remaining methods are inert no-ops.
//
// RunItems calls UpdateProgress concurrently from every shard worker, but the
// wrapped progress callback (see book_signature_scan.go) is written for serial
// invocation. The mutex therefore serializes every callback and, under the same
// lock, increments a counter so the callback always sees a strictly increasing
// done value with no lost updates. We intentionally ignore RunItems' per-item
// `current` (== i+1, out of order under sharding) and report shards-finished.
type progressCallbackReporter struct {
	progress func(done, total int)
	mu       sync.Mutex
	done     int
}

func (p *progressCallbackReporter) UpdateProgress(_, total int, _ string) error {
	if p.progress == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done++
	p.progress(p.done, total)
	return nil
}

func (p *progressCallbackReporter) Log(_ slog.Level, _ string, _ ...slog.Attr) error { return nil }
func (p *progressCallbackReporter) Logger() *slog.Logger                             { return slog.Default() }
func (p *progressCallbackReporter) Checkpoint(_ any) error                           { return nil }
func (p *progressCallbackReporter) IsCanceled() bool                                 { return false }
func (p *progressCallbackReporter) SetCurrentItem(_ string)                          {}

func (p *progressCallbackReporter) RunPhase(ctx context.Context, _ string, fn func(context.Context, taskkit.Reporter) error) error {
	return fn(ctx, p)
}

func (p *progressCallbackReporter) Trigger(_ context.Context, _ string, _ any) error { return nil }
