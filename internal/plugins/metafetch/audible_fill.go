// file: internal/plugins/metafetch/audible_fill.go
// guid: 43b2514f-f678-47aa-9da5-1267932d0c32

package metafetch

// metafetch.audible-fill: give a book that has an ASIN every detail Audible
// has for that ASIN and the book lacks (fillFields): cover, narrator,
// publisher, language, release year, series number, ISBN, description, genre,
// subtitle, abridged and Audible's runtime. A fetch that wrote only
// identifiers (the ASIN backfill, an .nfo import, a rename) leaves the rest
// blank, and only applying a match filled them.
//
// It is a FILL, never a replacement. A field with a value is left alone, and
// so are a locked field and a stored cover file. A book is skipped when it has
// no ASIN, is trashed or merged away, or is a manual-only library (Doctor Who
// / Big Finish / Torchwood, owner rule).
//
// Some stored ASINs are wrong, and a wrong detail is worse than none, so the
// product must also be the book: the ASIN Audible answers is the one asked
// for, and confirmProduct (the ASIN backfill's known-identity check: title,
// author, runtime, volume, edition) says so. A book that fails it is counted
// and listed with the reason, not filled. A record the owner rejected for the
// book is refused.
//
// The right book can still be another recording of it, so narrator, publisher,
// year, ISBN, abridged and Audible's length also need the two lengths to be
// within 5% (sameRecording); the result counts what was held back.
//
// A cover image is stored under its content hash ({root}/.covers), so a cover
// someone uploads during the download is never overwritten. The fields are set
// in one write under the book's lock, after every check is made again on the
// fresh row. No audio file is touched. Each write records metadata-history
// rows, so a book is revertable on its own.
//
// asin-backfill runs fillBook on every book it gives an ASIN (its
// fillDetails), so a new ID brings its details with it.
//
// Rate, resume and workers are the description backfill's: every lookup goes
// through providerhttp.Client("audible"); ResumeContinue with an after_book_id
// page cursor, and a re-run from zero skips the books already filled.

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

const (
	audibleFillOpID = "metafetch.audible-fill"

	audibleFillKind = tasks.Kind("books." + audibleFillOpID)

	audibleFillHelp = "Fills every blank detail of a book that has an ASIN from Audible's record for that ASIN: cover, narrator, " +
		"publisher, language, release year, series number, ISBN, description, genre, subtitle, abridged, explicit and " +
		"Audible's length. Never replaces a value, except what a wrong ASIN's record had put there. Fills only when Audible's record agrees with the book's title, author and " +
		"length; the others are listed with the reason. An ASIN that belongs to another " +
		"edition, or to another country's store, is replaced when narrator and length prove the right one, and listed when they do not. Narrator, publisher, year, ISBN, abridged and length also need " +
		"the lengths within 5%, since a bigger gap is usually another recording. Skips locked fields, trashed, merged and manual-only books, and " +
		"records you rejected. Does not change audio files. Records history per book. Preview mode lists what would " +
		"change and stores nothing. A book asked about in the last 30 days is skipped unless its ASIN, title, author, " +
		"length or blanks changed, and a value you undid or cleared is not put back; recheck, or naming the book, " +
		"asks anyway. Params: fields (default all, for example cover_url), book_ids, limit, workers (default 4), recheck, " +
		"replace_cover (with book_ids: also replaces the cover a book has)."

	audibleFillDefaultWorkers = 4
	audibleFillMaxWorkers     = 8
	audibleFillPageSize       = 100

	// audibleFillMaxConsecutiveErrors stops the run when Audible, or its
	// image host, is down.
	audibleFillMaxConsecutiveErrors = 25

	// audibleFillSampleCap bounds each list in the result.
	audibleFillSampleCap = 2000

	// fillValueCap bounds a value in the result's list (descriptions).
	fillValueCap = 200

	fillHistorySource     = "Audible (audible-fill)"
	fillHistoryChangeType = "fetched"
	fillHistoryBatch      = "audible-fill-"

	// Reasons of a book that could not be compared at all.
	fillReasonNoTitle  = "no_title"
	fillReasonNoAuthor = "no_author"
)

// errFillChangedMeanwhile aborts a write when the book got its details, a lock
// or another ASIN, or was retired, between the lookup and the write.
var errFillChangedMeanwhile = errors.New("fields filled or locked, asin changed or book retired during the lookup")

// coverStore is the cover files the job reads and adds to.
type coverStore interface {
	// Has reports whether an id-named cover file is stored for the book.
	Has(bookID string) bool
	// Save downloads the image, stores it and returns the cover_url naming it.
	Save(ctx context.Context, coverURL string) (localURL string, err error)
	// Shows reports whether the book's cover (current is its cover_url) is the
	// image at coverURL, byte for byte. It stores nothing.
	Shows(ctx context.Context, bookID, current, coverURL string) (bool, error)
	// Retire puts the book's id-named cover file aside, so that the row's
	// cover_url is the cover everywhere.
	Retire(bookID string) error
}

// diskCovers is coverStore over the library root.
type diskCovers struct{ root func() string }

func (d diskCovers) Has(bookID string) bool {
	root := d.root()
	return root != "" && metadata.CoverPathForBook(root, bookID) != ""
}

func (d diskCovers) Save(ctx context.Context, coverURL string) (string, error) {
	img, err := metadata.FetchCoverImage(ctx, coverURL)
	if err != nil {
		return "", err
	}
	stored, err := metadata.StoreCoverImage(d.root(), img)
	if err != nil {
		return "", err
	}
	return metadata.LocalCoverURL(stored), nil
}

func (d diskCovers) Shows(ctx context.Context, bookID, current, coverURL string) (bool, error) {
	img, err := metadata.FetchCoverImage(ctx, coverURL)
	if err != nil {
		return false, err
	}
	if own := metadata.CoverPathForBook(d.root(), bookID); own != "" {
		data, err := os.ReadFile(own)
		if err != nil {
			return false, err
		}
		return bytes.Equal(data, img.Data), nil
	}
	// A stored image is named by its hash.
	name := path.Base(current)
	return strings.TrimSuffix(name, path.Ext(name)) == img.SHA256(), nil
}

func (d diskCovers) Retire(bookID string) error {
	own := metadata.CoverPathForBook(d.root(), bookID)
	if own == "" {
		return nil
	}
	return os.Rename(own, own+".replaced")
}

// audibleFillReads is every read the core takes (rule R10).
type audibleFillReads interface {
	descBackfillReads
	detailsFillReads
}

// detailsFillReads is what the details fill reads beside a backfill's own
// readers.
type detailsFillReads interface {
	versionGroupReads
	fillAskedReads
}

// fillAskedReads is what tells whether a book was asked about, or a value taken
// away, before (audible_fill_asked.go).
type fillAskedReads interface {
	GetRaw(key string) ([]byte, error)
	GetMetadataChangeHistory(bookID, field string, limit int) ([]database.MetadataChangeRecord, error)
	// GetBookIDsByISBNASIN finds another book that holds an ASIN.
	GetBookIDsByISBNASIN(isbn10, isbn13, asin string) ([]string, error)
}

// audibleFillWriter is every write the core makes: the book row, its history
// row, the asked marker and the shared search answers.
type audibleFillWriter interface {
	descBackfillWriter
	SetRawPCache(key string, value []byte) error
	SetRawASINMiss(key string, value []byte) error
}

type audibleFillEnv struct {
	kindEnv
	Store     audibleFillReads
	Writer    audibleFillWriter
	NewClient func() audibleIdentitySearcher
	Covers    coverStore
}

type audibleFillParams struct {
	// Fields limits the run to these fields; empty means all (fillFields).
	Fields      []string `json:"fields,omitempty"`
	BookIDs     []string `json:"book_ids,omitempty"`
	Limit       int      `json:"limit,omitempty"`
	Workers     int      `json:"workers,omitempty"`
	AfterBookID string   `json:"after_book_id,omitempty"`
	// Recheck asks again about books asked in the last 30 days, and fills
	// values a person undid or cleared. Books named in BookIDs always are.
	Recheck bool `json:"recheck,omitempty"`
	// ReplaceCover also replaces the cover a book has. Only for books named in
	// BookIDs.
	ReplaceCover bool `json:"replace_cover,omitempty"`
}

type audibleFillCheckpoint struct {
	AfterBookID string `json:"after_book_id"`
}

// audibleFillChange is one filled (or, in preview, would-be) book.
type audibleFillChange struct {
	BookID       string `json:"book_id"`
	Title        string `json:"title"`
	ASIN         string `json:"asin"`
	AudibleTitle string `json:"audible_title"`
	// Fields is each filled field's value. A description is cut to its start.
	Fields map[string]string `json:"fields"`
}

// fillUnconfirmed is one book whose ASIN names a product that does not agree
// with the book.
type fillUnconfirmed struct {
	BookID       string `json:"book_id"`
	Title        string `json:"title"`
	ASIN         string `json:"asin"`
	AudibleTitle string `json:"audible_title"`
	Reason       string `json:"reason"`
}

// audibleFillResult is the op's persisted result.
type audibleFillResult struct {
	DryRun  bool  `json:"dry_run"`
	Scanned int64 `json:"scanned"`
	// Skipped before any request.
	SkippedComplete   int64 `json:"skipped_complete"`
	SkippedNoASIN     int64 `json:"skipped_no_asin"`
	SkippedRetired    int64 `json:"skipped_retired"`
	SkippedLocked     int64 `json:"skipped_locked"`
	SkippedManualOnly int64 `json:"skipped_manual_only"`
	SkippedLimit      int64 `json:"skipped_limit"`
	// SkippedAsked counts books Audible was asked about in the last 30 days,
	// with nothing about them changed since.
	SkippedAsked int64 `json:"skipped_asked"`
	// ClearedByPerson counts books whose only blanks are values a person undid
	// or cleared.
	ClearedByPerson int64 `json:"cleared_by_person"`
	// Looked up on Audible.
	Lookups      int64 `json:"lookups"`
	NotOnAudible int64 `json:"not_on_audible"`
	// CoverNotFound counts books whose Audible cover link answered 404 or 410.
	// Their other fields are still filled.
	CoverNotFound int64 `json:"cover_not_found"`
	NothingToAdd  int64 `json:"nothing_to_add"`
	OwnerRejected int64 `json:"owner_rejected"`
	NotConfirmed  int64 `json:"not_confirmed"`
	// NotConfirmedReasons counts NotConfirmed by reason code.
	NotConfirmedReasons map[string]int64 `json:"not_confirmed_reasons,omitempty"`
	// Filled counts books; FilledFields counts them per field.
	Filled       int64            `json:"filled"`
	FilledFields map[string]int64 `json:"filled_fields,omitempty"`
	// BlankFields counts, per field, the books with an ASIN that lack it,
	// locked ones included.
	BlankFields map[string]int64 `json:"blank_fields,omitempty"`
	// HeldFields counts, per field, the values not filled because the lengths
	// do not show the product to be the same recording (sameRecording).
	HeldFields map[string]int64 `json:"held_fields,omitempty"`
	// NoSeries counts confirmed books in no series that Audible puts in one.
	NoSeries         int64 `json:"no_series"`
	ChangedMeanwhile int64 `json:"changed_meanwhile"`
	Errored          int64 `json:"errored"`
	HistoryFailed    int   `json:"history_failed"`
	// ExplicitSpread counts the other copies of a book, in its version group,
	// that got its explicit mark.
	ExplicitSpread int64               `json:"explicit_spread"`
	Changes        []audibleFillChange `json:"changes,omitempty"`
	Unconfirmed    []fillUnconfirmed   `json:"unconfirmed,omitempty"`
	// ASINsCorrected counts the books given the right edition's ASIN
	// (audible_fill_edition.go), ASINsInDoubt those whose ASIN does not fit but
	// no other is proven. Editions lists both.
	ASINsCorrected int64         `json:"asins_corrected"`
	ASINsInDoubt   int64         `json:"asins_in_doubt"`
	Editions       []fillEdition `json:"editions,omitempty"`
	// ListsDropped counts rows past the cap of any list.
	ListsDropped int `json:"lists_dropped,omitempty"`
}

type audibleFillRun struct {
	store      audibleFillReads
	covers     coverStore
	newClient  func() audibleIdentitySearcher
	items      kindItemsFunc
	checkpoint func(state any) error
	writer     *repairs.Writer
	raw        audibleFillWriter
	// explicit writes the explicit flag, and gives it to the book's group.
	explicit *explicitBackfillRun
	log      logger.LevelLogger
	dry      bool
	// recheck asks about every book, whatever was asked before.
	recheck bool
	// editions also checks that the ASIN is the edition the book holds.
	editions bool
	fields   []fillField
	limit    int64
	workers  int

	// lookupFails and saveFails are failures in a row, one per host.
	lookupFails, saveFails atomic.Int64

	scanned, complete, noASIN, retired, locked, manualOnly, overLimit,
	lookups, notOnAudible, coverNotFound, nothing, noSeries, rejected, filled, meanwhile, askedBefore, cleared, asinCorrected, asinDoubt, errored atomic.Int64

	mu          sync.Mutex
	changes     []audibleFillChange
	unconfirmed []fillUnconfirmed
	editionRows []fillEdition
	reasons     map[string]int64
	filledBy    map[string]int64
	blankBy     map[string]int64
	heldBy      map[string]int64
	dropped     int
}

func audibleFillWorkers(n int) int {
	if n <= 0 {
		n = audibleFillDefaultWorkers
	}
	return min(n, audibleFillMaxWorkers)
}

// audibleFillParallelism is the book pool (rule R4).
func audibleFillParallelism(workers int) tasks.Parallelism {
	return tasks.Fixed(workers, "Audible's token bucket is the throttle; workers param, default 4, clamped 1..8; each worker takes a disjoint book")
}

func newAudibleFillRun(env audibleFillEnv, fields []fillField) *audibleFillRun {
	run := &audibleFillRun{
		store: env.Store, covers: env.Covers, newClient: env.NewClient, items: env.Items, checkpoint: env.Checkpoint,
		log: logger.New("audible-fill"), dry: !env.Live, fields: fields,
		reasons: map[string]int64{}, filledBy: map[string]int64{}, blankBy: map[string]int64{}, heldBy: map[string]int64{},
	}
	run.explicit = &explicitBackfillRun{store: env.Store, log: run.log, dry: run.dry, changes: make(chan explicitBackfillChange)}
	if env.Live {
		run.raw = env.Writer
		run.writer = repairs.NewWriter(env.Writer, env.Writer, fillHistorySource, fillHistoryChangeType, fillHistoryBatch)
		run.explicit.writer = repairs.NewWriter(keepUpdatedAt(env.Writer), env.Writer, fillHistorySource, fillHistoryChangeType, fillHistoryBatch)
	}
	return run
}

// audibleFillCore is the body of the op.
func audibleFillCore(ctx context.Context, params audibleFillParams, env audibleFillEnv) (audibleFillResult, error) {
	fields, err := selectFillFields(params.Fields)
	if err != nil {
		return audibleFillResult{DryRun: !env.Live}, err
	}
	if params.ReplaceCover {
		if len(params.BookIDs) == 0 {
			return audibleFillResult{DryRun: !env.Live}, errors.New("replace_cover needs book_ids: it replaces the cover of the books you name")
		}
		fields = replacingCover(fields)
	}
	run := newAudibleFillRun(env, fields)
	run.limit = int64(max(params.Limit, 0))
	run.workers = audibleFillWorkers(params.Workers)
	run.recheck = params.Recheck || len(params.BookIDs) > 0
	run.editions = len(params.Fields) == 0
	cursor := params.AfterBookID
	if len(params.BookIDs) == 0 && env.Restore != nil {
		var cp audibleFillCheckpoint
		if ok, err := env.Restore(&cp); err != nil {
			run.log.Warn("reading the checkpoint failed; starting from the params: %s", logger.SanitizeLogValue(err.Error()))
		} else if ok {
			cursor = cp.AfterBookID
		}
	}
	run.log.Info("starting: dry_run=%t fields=%d workers=%d limit=%d book_ids=%d resume_after=%s",
		run.dry, len(fields), run.workers, params.Limit, len(params.BookIDs), logger.SanitizeLogValue(cursor))

	if len(params.BookIDs) > 0 {
		err = run.runBookIDs(ctx, params.BookIDs)
	} else {
		err = run.runLibrary(ctx, cursor)
	}
	res := run.result()
	run.log.Info("finished (dry_run=%t): %s; err=%v", run.dry, run.summary(), err)
	return res, err
}

func (r *audibleFillRun) summary() string {
	verb := "books filled"
	if r.dry {
		verb = "books it would fill"
	}
	r.mu.Lock()
	notConfirmed := r.notConfirmedLocked()
	r.mu.Unlock()
	return fmt.Sprintf("scanned %d, asked before %d, lookups %d, %s %d, product does not match the book %d, nothing to add %d, not on audible %d, cover not found %d, errored %d",
		r.scanned.Load(), r.askedBefore.Load(), r.lookups.Load(), verb, r.filled.Load(), notConfirmed, r.nothing.Load(), r.notOnAudible.Load(), r.coverNotFound.Load(), r.errored.Load())
}

func (r *audibleFillRun) notConfirmedLocked() int64 {
	var n int64
	for _, c := range r.reasons {
		n += c
	}
	return n
}

func (r *audibleFillRun) result() audibleFillResult {
	historyFailed := 0
	if r.writer != nil {
		historyFailed = r.writer.HistoryFailed() + r.explicit.writer.HistoryFailed()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return audibleFillResult{
		DryRun: r.dry, Scanned: r.scanned.Load(),
		SkippedComplete: r.complete.Load(), SkippedNoASIN: r.noASIN.Load(), SkippedRetired: r.retired.Load(),
		SkippedLocked: r.locked.Load(), SkippedManualOnly: r.manualOnly.Load(), SkippedLimit: r.overLimit.Load(),
		SkippedAsked: r.askedBefore.Load(), ClearedByPerson: r.cleared.Load(), ExplicitSpread: r.explicit.spread.Load(),
		Lookups: r.lookups.Load(), NotOnAudible: r.notOnAudible.Load(), CoverNotFound: r.coverNotFound.Load(), NothingToAdd: r.nothing.Load(),
		OwnerRejected: r.rejected.Load(), NotConfirmed: r.notConfirmedLocked(), NotConfirmedReasons: maps.Clone(r.reasons),
		Filled: r.filled.Load(), FilledFields: maps.Clone(r.filledBy), BlankFields: maps.Clone(r.blankBy), HeldFields: maps.Clone(r.heldBy), NoSeries: r.noSeries.Load(),
		ChangedMeanwhile: r.meanwhile.Load() + r.explicit.meanwhile.Load(), Errored: r.errored.Load() + r.explicit.errored.Load(), HistoryFailed: historyFailed,
		Changes: r.changes, Unconfirmed: r.unconfirmed,
		ASINsCorrected: r.asinCorrected.Load(), ASINsInDoubt: r.asinDoubt.Load(), Editions: r.editionRows, ListsDropped: r.dropped,
	}
}

// counted tallies one fill (or, in preview, would-be fill).
func (r *audibleFillRun) counted(c audibleFillChange, plan []plannedFill) {
	r.filled.Add(1)
	c.Fields = make(map[string]string, len(plan))
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range plan {
		r.filledBy[p.field.key]++
		c.Fields[p.field.key] = truncateRunes(p.value, fillValueCap)
	}
	if len(r.changes) >= audibleFillSampleCap {
		r.dropped++
		return
	}
	r.changes = append(r.changes, c)
}

// hold tallies the recording's fields among what the product could fill.
func (r *audibleFillRun) hold(plan []plannedFill) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range plan {
		if p.field.recording {
			r.heldBy[p.field.key]++
		}
	}
}

// refuse tallies a book whose ASIN's product is not confirmed to be it.
func (r *audibleFillRun) refuse(reason, detail string, u fillUnconfirmed) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reasons[reason]++
	if len(r.unconfirmed) >= audibleFillSampleCap {
		r.dropped++
		return
	}
	u.Reason = detail
	r.unconfirmed = append(r.unconfirmed, u)
}

func (r *audibleFillRun) runBooks(ctx context.Context, books []database.Book, offset, total int) error {
	return r.items(ctx, audibleFillParallelism(r.workers), len(books), kindItemsOptions{
		ProgressBase: offset, ProgressTotal: total,
		Label: func(i, t int) string { return fmt.Sprintf("Books %d/%d (%s)", offset+i+1, t, r.summary()) },
	}, func(ctx context.Context, i int) error { return r.fillBook(ctx, books[i]) })
}

func (r *audibleFillRun) runLibrary(ctx context.Context, cursor string) error {
	total, err := r.store.CountAllBooks()
	if err != nil {
		r.log.Warn("counting books failed; progress is unsized: %s", logger.SanitizeLogValue(err.Error()))
		total = 0
	}
	done := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := r.store.GetAllBooksFullFrom(cursor, audibleFillPageSize)
		if err != nil {
			return fmt.Errorf("load books after %q: %w", cursor, err)
		}
		if len(page) == 0 {
			return nil
		}
		if err := r.runBooks(ctx, page, done, max(total, done+len(page))); err != nil {
			return err
		}
		done += len(page)
		cursor = page[len(page)-1].ID
		if err := r.checkpoint(audibleFillCheckpoint{AfterBookID: cursor}); err != nil {
			r.log.Warn("checkpoint at %s failed: %s", logger.SanitizeLogValue(cursor), logger.SanitizeLogValue(err.Error()))
		}
		if r.limit > 0 && r.lookups.Load() >= r.limit {
			return nil
		}
	}
}

func (r *audibleFillRun) runBookIDs(ctx context.Context, ids []string) error {
	books := make([]database.Book, 0, len(ids))
	for _, id := range ids {
		b, err := r.store.GetBookByID(strings.TrimSpace(id))
		if err != nil || b == nil {
			r.errored.Add(1)
			r.log.Warn("loading book %s failed; skipped: %v", logger.SanitizeLogValue(id), err)
			continue
		}
		books = append(books, *b)
	}
	return r.runBooks(ctx, books, 0, len(books))
}

// doubledRuntimeRatio is how close to exactly twice the product's runtime a
// book must run for its audio to count as stored twice.
const doubledRuntimeRatio = 0.02

// onceThrough is the length of one copy of the book's audio: half of sec when
// that is twice want, else sec.
func onceThrough(sec int, want float64) int {
	if want > 0 && math.Abs(float64(sec)-2*want) <= doubledRuntimeRatio*2*want {
		return sec / 2
	}
	return sec
}

// confirmProduct reports whether the product under the book's own ASIN is the
// book. It is checkKnownIdentity, asked again in the cases where the
// 2026-12-22 preview refused a record that says the same thing in another
// form. The ASIN gate itself is unchanged: these rest on the ASIN the book
// already has, which the gate's other caller is still looking for.
//
//   - A credit that holds several people ("C. B. Titus, Seersucker") also
//     counts as each of them.
//   - A book that runs twice the product's length, within 2%, has its audio
//     twice (both an m4b and its mp3s). Any other length conflict stands: a
//     wrong ASIN often brought its title and author along with it, and then
//     the length is the only thing that still tells.
//   - A stored title that is the product's full title, parenthesis, subtitle
//     and all, is not a title or box-set conflict when the length agrees.
func confirmProduct(f asinBookFacts, id metadata.AudibleIdentity) (ok bool, reason, detail string) {
	f.Authors = splitCredits(f.Authors)
	want := float64(id.RuntimeMin) * 60
	f.RuntimeSec = onceThrough(f.RuntimeSec, want)
	v, reason, detail := checkKnownIdentity(f, id)
	if v == identityOK {
		return true, "", ""
	}
	raw := normTitle(cmp.Or(f.RawTitle, f.Title))
	sameTitle := raw != "" && (raw == normTitle(id.Title) || raw == normTitle(id.Title+" "+id.Subtitle))
	sameLength := want > 0 && f.RuntimeSec > 0 && math.Abs(float64(f.RuntimeSec)-want) <= runtimeCorroborateRatio*want
	if !sameTitle || !sameLength {
		return false, reason, detail
	}
	switch reason {
	case rejectBoxSet:
		// The gate stops at the box set, so the author is still unread.
		if asinAuthorMatches(f.Authors, id.Authors) {
			return true, "", ""
		}
	case rejectTitle:
		// Ask again with the title settled, so every later rule still runs. A volume
		// in the raw title is the product's own text here, so it proves nothing.
		f.Title, f.RawTitle, id.Subtitle = id.Title, "", ""
		if v, reason, detail = checkKnownIdentity(f, id); v == identityOK {
			return true, "", ""
		}
	}
	return false, reason, detail
}

// splitCredits adds each full name (two words or more) of a comma- or
// semicolon-joined credit to the list. One word is not taken alone: "Henry,
// James" is James Henry.
func splitCredits(names []string) []string {
	out := slices.Clone(names)
	for _, n := range names {
		parts := strings.FieldsFunc(n, func(r rune) bool { return r == ',' || r == ';' })
		if len(parts) < 2 {
			continue
		}
		for _, p := range parts {
			if len(strings.Fields(p)) > 1 {
				out = append(out, strings.TrimSpace(p))
			}
		}
	}
	return out
}

func bookHasCover(b *database.Book) bool {
	return b.CoverURL != nil && strings.TrimSpace(*b.CoverURL) != ""
}

// blankFields is the selected fields b lacks. A cover file on disk is a cover.
func (r *audibleFillRun) blankFields(b *database.Book) []fillField {
	return openFields(b, database.FieldLocks{}, slices.DeleteFunc(slices.Clone(r.fields), func(f fillField) bool {
		return f.key == database.FieldKeyCoverURL && !f.replace && r.covers.Has(b.ID)
	}))
}

// fillBook is one book. It returns an error only for cancellation or an
// outage; every per-book outcome is counted and returns nil.
func (r *audibleFillRun) fillBook(ctx context.Context, b database.Book) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.scanned.Add(1)
	asin := ""
	if b.ASIN != nil {
		asin = strings.TrimSpace(*b.ASIN)
	}
	switch {
	case b.IsRetired():
		r.retired.Add(1)
		return nil
	case asin == "":
		r.noASIN.Add(1)
		return nil
	}
	blank := r.blankFields(&b)
	// A book that lacks nothing is still asked about once: its ASIN, and what
	// came with it, can be another edition's.
	checkASIN := r.editions && b.Duration != nil && *b.Duration > 0
	if len(blank) == 0 && !checkASIN {
		r.complete.Add(1)
		return nil
	}
	r.mu.Lock()
	for _, f := range blank {
		r.blankBy[f.key]++
	}
	r.mu.Unlock()
	locks, err := database.LoadFieldLocks(r.store, b.ID)
	if err != nil {
		r.bookError(b.ID, "read field locks", err)
		return nil
	}
	open := openFields(&b, locks, blank)
	done := &r.complete
	if len(blank) > 0 {
		done = &r.locked
	}
	if len(open) == 0 && !checkASIN {
		done.Add(1)
		return nil
	}
	title := strings.TrimSpace(b.Title)
	if title == "" && b.TranscribedTitle != nil {
		title = strings.TrimSpace(*b.TranscribedTitle)
	}
	if skip, err := bookManualOnly(r.store, &b, title); err != nil {
		r.bookError(b.ID, "owner-manual check", err)
		return nil
	} else if skip {
		r.manualOnly.Add(1)
		return nil
	}
	authors, err := database.LiveBookAuthorNames(r.store, &b)
	if err != nil {
		r.bookError(b.ID, "read authors", err)
		return nil
	}
	if authorsManualOnly(authors) {
		r.manualOnly.Add(1)
		return nil
	}
	listed := fillUnconfirmed{BookID: b.ID, Title: b.Title, ASIN: asin}
	// Without a title and an author there is nothing to confirm the ASIN by.
	switch {
	case len(open) == 0 && (title == "" || len(authors) == 0):
		done.Add(1)
		return nil
	case title == "":
		r.refuse(fillReasonNoTitle, fillReasonNoTitle, listed)
		return nil
	case len(authors) == 0:
		r.refuse(fillReasonNoAuthor, fillReasonNoAuthor, listed)
		return nil
	}
	question := fillQuestion(&b, title, authors)
	if !r.recheck {
		seen, err := r.asked(b.ID, question, open)
		if err != nil {
			r.bookError(b.ID, "read what was asked before", err)
			return nil
		}
		if seen {
			if len(open) > 0 {
				done = &r.askedBefore
			}
			done.Add(1)
			return nil
		}
		kept := open[:0:0]
		for _, f := range open {
			cleared, err := r.clearedByPerson(b.ID, f)
			if err != nil {
				r.bookError(b.ID, "read change history", err)
				return nil
			}
			if !cleared {
				kept = append(kept, f)
			}
		}
		if len(kept) == 0 && len(open) > 0 && !checkASIN {
			r.cleared.Add(1)
			r.markAsked(b.ID, question, open)
			return nil
		}
		if len(kept) == 0 && len(open) > 0 {
			done = &r.cleared
		}
		return r.lookUp(ctx, fillSubject{b: &b, asin: asin, title: title, authors: authors, locks: locks, open: kept, nothingOpen: done}, open, listed)
	}
	return r.lookUp(ctx, fillSubject{b: &b, asin: asin, title: title, authors: authors, locks: locks, open: open, nothingOpen: done}, open, listed)
}

// fillSubject is one book being filled. A corrected ASIN changes b and asin.
type fillSubject struct {
	b       *database.Book
	asin    string
	title   string
	authors []string
	locks   database.FieldLocks
	// open is the fields to fill; nothingOpen counts a book that has none.
	open        []fillField
	nothingOpen *atomic.Int64
}

// lookUp asks Audible for the product and fills the open fields from it. blank
// is every field the answer settles: open, and those left out of it.
func (r *audibleFillRun) lookUp(ctx context.Context, sub fillSubject, blank []fillField, listed fillUnconfirmed) error {
	if n := r.lookups.Add(1); r.limit > 0 && n > r.limit {
		r.lookups.Add(-1)
		r.overLimit.Add(1)
		return nil
	}
	id, err := r.newClient().LookupIdentityByASIN(ctx, sub.asin)
	if err != nil {
		return r.hostError(ctx, sub.b.ID, "Audible ASIN lookup", err, &r.lookupFails)
	}
	r.lookupFails.Store(0)
	facts, err := loadBookFacts(r.store, sub.b, sub.title, sub.authors)
	if err != nil {
		r.bookError(sub.b.ID, "read book facts", err)
		return nil
	}
	// The product must be the one asked for: Audible can answer an old ASIN
	// with its replacement.
	if id != nil && !strings.EqualFold(strings.TrimSpace(id.ASIN), sub.asin) {
		id = nil
	}
	settled := true
	if r.editions {
		if id, settled, err = r.rightEdition(ctx, &sub, facts, id); err != nil {
			return err
		}
	}
	if settled {
		settled, err = r.fillFrom(ctx, &sub, facts, id, listed)
	}
	if settled {
		r.markAsked(sub.b.ID, fillQuestion(sub.b, sub.title, sub.authors), blank)
	}
	return err
}

// fillFrom fills the open fields from Audible's answer. settled reports that
// asking again would change nothing: a failure or a book that changed meanwhile
// is not settled.
func (r *audibleFillRun) fillFrom(ctx context.Context, sub *fillSubject, facts asinBookFacts, id *metadata.AudibleIdentity, listed fillUnconfirmed) (settled bool, err error) {
	b, asin, open := *sub.b, sub.asin, sub.open
	if len(open) == 0 {
		sub.nothingOpen.Add(1)
		return true, nil
	}
	if id == nil {
		r.notOnAudible.Add(1)
		return true, nil
	}
	if candidateManualOnly(*id) {
		r.manualOnly.Add(1)
		return true, nil
	}
	if ok, reason, detail := confirmProduct(facts, *id); !ok {
		listed.AudibleTitle = id.Title
		r.refuse(reason, detail, listed)
		return true, nil
	}
	isbn := normISBN13(id.ISBN)
	rejected, err := audibleRecordRejected(r.store, b.ID, id.Title, asin, isbn)
	if err != nil {
		r.bookError(b.ID, "read owner rejections", err)
		return false, nil
	}
	if rejected {
		r.rejected.Add(1)
		return true, nil
	}
	if b.SeriesID == nil && len(id.Series) > 0 {
		r.noSeries.Add(1)
	}
	seriesName := ""
	if b.SeriesID != nil {
		seriesName = facts.SeriesName
	}
	if !sameRecording(facts.RuntimeSec, id.RuntimeMin) || (r.editions && otherNarrator(&b, sub.authors, id)) {
		r.hold(planFill(&b, seriesName, database.FieldLocks{}, open, id, ""))
		open = slices.DeleteFunc(open, func(f fillField) bool { return f.recording })
	}
	// open holds no locked field; write reads the locks again.
	plan := planFill(&b, seriesName, database.FieldLocks{}, open, id, strings.TrimSpace(id.CoverURL))
	if len(plan) == 0 {
		r.nothing.Add(1)
		return true, nil
	}
	change := audibleFillChange{BookID: b.ID, Title: b.Title, ASIN: asin, AudibleTitle: id.Title}
	isFlag := func(p plannedFill) bool { return p.field.key == fillKeyExplicit }
	var written []plannedFill
	settled = true
	if i := slices.IndexFunc(plan, isFlag); i >= 0 {
		if r.explicit.apply(ctx, b, asin, *id.Explicit) {
			written = append(written, plan[i])
		} else {
			settled = false
		}
		plan = slices.DeleteFunc(plan, isFlag)
		open = slices.DeleteFunc(slices.Clone(open), func(f fillField) bool { return f.key == fillKeyExplicit })
	}
	if r.dry {
		r.counted(change, append(plan, written...))
		return true, nil
	}
	if len(plan) > 0 {
		rows, ok, ferr := r.fillRow(ctx, &b, asin, seriesName, open, plan, id)
		written, settled, err = append(rows, written...), settled && ok, ferr
	}
	if len(written) > 0 {
		r.counted(change, written)
	}
	// What was written is the book's now: the next run asks the same question.
	for _, p := range written {
		if p.field.key == database.FieldKeyNarrator {
			sub.b.Narrator = &p.value
		}
	}
	return settled && err == nil, err
}

// fillRow downloads the planned cover and writes the book row. settled is as in
// fillFrom.
func (r *audibleFillRun) fillRow(ctx context.Context, b *database.Book, asin, seriesName string, open []fillField, plan []plannedFill, id *metadata.AudibleIdentity) (written []plannedFill, settled bool, err error) {
	// Downloaded before the book is locked: a lock is never held across a
	// network request (holdBackfillBook). A cover that cannot be had does not
	// cost the book its other fields.
	settled = true
	local := ""
	var outage error
	if i := slices.IndexFunc(plan, func(p plannedFill) bool { return p.field.key == database.FieldKeyCoverURL }); i >= 0 {
		local, err = r.covers.Save(ctx, plan[i].value)
		switch {
		case err == nil:
			r.saveFails.Store(0)
		case errors.Is(err, metadata.ErrCoverTooSmall):
		case errors.Is(err, metadata.ErrCoverNotFound):
			// A dead link: the host answered, so it is not an outage.
			r.saveFails.Store(0)
			r.coverNotFound.Add(1)
			r.log.Warn("cover not found; the book's other fields are still filled: book_id=%s err=%s",
				logger.SanitizeLogValue(b.ID), logger.SanitizeLogValue(err.Error()))
		default:
			settled = false
			if outage = r.hostError(ctx, b.ID, "cover download", err, &r.saveFails); ctx.Err() != nil {
				return nil, false, outage
			}
		}
		if local == "" && len(plan) == 1 {
			if errors.Is(err, metadata.ErrCoverTooSmall) {
				r.nothing.Add(1)
			}
			return nil, settled, outage
		}
	}
	written, ok, err := r.write(ctx, b, asin, seriesName, open, id, local)
	if err != nil {
		return nil, false, err
	}
	return written, settled && ok, outage
}

// write fills the row as it stands under the book's lock, after making every
// check again.
func (r *audibleFillRun) write(ctx context.Context, b *database.Book, asin, seriesName string, open []fillField, id *metadata.AudibleIdentity, cover string) (written []plannedFill, settled bool, err error) {
	bookID := b.ID
	release, gone, err := holdBackfillBook(ctx, r.store.GetBookByID, bookID)
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		r.bookError(bookID, "lock book", err)
		return nil, false, nil
	case gone:
		r.meanwhile.Add(1)
		return nil, false, nil
	}
	defer release()
	var plan []plannedFill
	_, err = r.writer.Modify(bookID, func(fresh *database.Book) error {
		if fresh.IsRetired() || fresh.ASIN == nil || !strings.EqualFold(strings.TrimSpace(*fresh.ASIN), asin) {
			return errFillChangedMeanwhile
		}
		l, lerr := database.LoadFieldLocks(r.store, bookID)
		if lerr != nil {
			return fmt.Errorf("read field locks: %w", lerr)
		}
		rejected, rerr := audibleRecordRejected(r.store, bookID, id.Title, asin, normISBN13(id.ISBN))
		if rerr != nil {
			return rerr
		}
		if rejected {
			return errOwnerRejectedRecord
		}
		series := seriesName
		if fresh.SeriesID == nil || b.SeriesID == nil || *fresh.SeriesID != *b.SeriesID {
			series = "" // moved to another series: the number is not its
		}
		coverNow, has := cover, r.covers.Has(bookID)
		if replacing := replacesCover(open); has && !replacing || !has && replacing && deref(fresh.CoverURL) == cover {
			coverNow = "" // it has a cover, or already has this one
		}
		plan = planFill(fresh, series, l, open, id, coverNow)
		if len(plan) == 0 {
			return errFillChangedMeanwhile
		}
		for _, p := range plan {
			p.field.set(fresh, p.value)
		}
		return nil
	})
	switch {
	case errors.Is(err, errOwnerRejectedRecord):
		r.rejected.Add(1)
		return nil, true, nil
	case errors.Is(err, errFillChangedMeanwhile):
		r.meanwhile.Add(1)
	case err != nil:
		r.bookError(bookID, "write details", err)
	default:
		if slices.ContainsFunc(plan, func(p plannedFill) bool { return p.field.replace }) {
			if err := r.covers.Retire(bookID); err != nil {
				r.bookError(bookID, "put the old cover file aside", err)
				return plan, false, nil
			}
		}
		return plan, true, nil
	}
	return nil, false, nil
}

// hostError counts a failed request and stops the run once a host has failed
// audibleFillMaxConsecutiveErrors times in a row.
func (r *audibleFillRun) hostError(ctx context.Context, bookID, what string, err error, inARow *atomic.Int64) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.bookError(bookID, what, err)
	if inARow.Add(1) >= audibleFillMaxConsecutiveErrors {
		return fmt.Errorf("%s: %d books in a row failed their %s; stopping (last: %w)",
			audibleFillOpID, audibleFillMaxConsecutiveErrors, what, err)
	}
	return nil
}

func (r *audibleFillRun) bookError(bookID, what string, err error) {
	r.errored.Add(1)
	r.log.Warn("%s failed; book left alone: book_id=%s err=%s",
		what, logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(err.Error()))
}

// truncateRunes is s cut to n runes, marked when cut.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
