// file: internal/plugins/metafetch/cover_backfill.go
// guid: 43b2514f-f678-47aa-9da5-1267932d0c32

package metafetch

// metafetch.cover-backfill: give a book that has an ASIN and no cover
// Audible's cover for that ASIN. A fetch that wrote only identifiers (the ASIN
// backfill, an .nfo import, a rename) leaves the book without artwork, and
// maintenance.folder-cover-backfill finds an image for almost none of them
// (3 of 26,453 on 2026-12-16).
//
// It is a FILL, never a replacement. A book is left alone when it has a
// cover_url or a stored cover file, no ASIN, a locked cover, is trashed or
// merged away, or is a manual-only library (Doctor Who / Big Finish /
// Torchwood, owner rule).
//
// Some stored ASINs are wrong, and a wrong cover is worse than none, so the
// product must also be the book: the ASIN Audible answers is the one asked
// for, and confirmCover (the ASIN backfill's known-identity check: title,
// author, runtime, volume, edition) says so. A book that fails it is counted
// and listed with the reason, not filled. A record the owner rejected for the
// book is refused.
//
// The image is stored under its content hash ({root}/.covers), so a cover
// someone uploads during the download is never overwritten, and cover_url is
// set under the book's lock after every check is made again. No audio file is
// touched. Each write records a metadata-history row, so a book is revertable
// on its own.
//
// Rate, resume and workers are the description backfill's: every lookup goes
// through providerhttp.Client("audible"); ResumeContinue with an after_book_id
// page cursor, and a re-run from zero skips the books already filled.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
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
	coverBackfillOpID = "metafetch.cover-backfill"

	coverBackfillKind = tasks.Kind("books." + coverBackfillOpID)

	coverBackfillHelp = "Adds Audible's cover to every book that has an ASIN and no cover. Never replaces a cover. " +
		"Fills only when Audible's product for the ASIN agrees with the book's title, author and length; the others " +
		"are listed with the reason. Skips locked covers, trashed, merged and manual-only books, and records you " +
		"rejected. Does not change audio files. Records history per book. Preview mode lists what would change and " +
		"downloads nothing. Params: book_ids, limit, workers (default 4)."

	coverBackfillDefaultWorkers = 4
	coverBackfillMaxWorkers     = 8
	coverBackfillPageSize       = 100

	// coverBackfillMaxConsecutiveErrors stops the run when Audible, or its
	// image host, is down.
	coverBackfillMaxConsecutiveErrors = 25

	// coverBackfillSampleCap bounds each list in the result.
	coverBackfillSampleCap = 2000

	coverHistorySource     = "Audible (cover-backfill)"
	coverHistoryChangeType = "fetched"
	coverHistoryBatch      = "cover-backfill-"

	// Reasons of a book that could not be compared at all.
	coverReasonNoTitle  = "no_title"
	coverReasonNoAuthor = "no_author"
)

// errCoverChangedMeanwhile aborts a write when the book got a cover, a lock or
// another ASIN, or was retired, between the lookup and the write.
var errCoverChangedMeanwhile = errors.New("cover set or locked, asin changed or book retired during the lookup")

// coverStore is the cover files the job reads and adds to.
type coverStore interface {
	// Has reports whether an id-named cover file is stored for the book.
	Has(bookID string) bool
	// Save downloads the image, stores it and returns the cover_url naming it.
	Save(ctx context.Context, coverURL string) (localURL string, err error)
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

type coverBackfillEnv struct {
	kindEnv
	Store     descBackfillReads
	Writer    descBackfillWriter
	NewClient func() audibleIdentitySearcher
	Covers    coverStore
}

type coverBackfillParams struct {
	BookIDs     []string `json:"book_ids,omitempty"`
	Limit       int      `json:"limit,omitempty"`
	Workers     int      `json:"workers,omitempty"`
	AfterBookID string   `json:"after_book_id,omitempty"`
}

type coverBackfillCheckpoint struct {
	AfterBookID string `json:"after_book_id"`
}

// coverBackfillChange is one filled (or, in preview, would-be) book.
type coverBackfillChange struct {
	BookID       string `json:"book_id"`
	Title        string `json:"title"`
	ASIN         string `json:"asin"`
	AudibleTitle string `json:"audible_title"`
	CoverURL     string `json:"cover_url"`
}

// coverUnconfirmed is one book whose ASIN names a product that does not agree
// with the book.
type coverUnconfirmed struct {
	BookID       string `json:"book_id"`
	Title        string `json:"title"`
	ASIN         string `json:"asin"`
	AudibleTitle string `json:"audible_title"`
	Reason       string `json:"reason"`
}

// coverBackfillResult is the op's persisted result.
type coverBackfillResult struct {
	DryRun  bool  `json:"dry_run"`
	Scanned int64 `json:"scanned"`
	// Skipped before any request.
	SkippedHasCover   int64 `json:"skipped_has_cover"`
	SkippedNoASIN     int64 `json:"skipped_no_asin"`
	SkippedRetired    int64 `json:"skipped_retired"`
	SkippedLocked     int64 `json:"skipped_locked"`
	SkippedManualOnly int64 `json:"skipped_manual_only"`
	SkippedLimit      int64 `json:"skipped_limit"`
	// Looked up on Audible.
	Lookups        int64 `json:"lookups"`
	NotOnAudible   int64 `json:"not_on_audible"`
	NoAudibleCover int64 `json:"no_audible_cover"`
	OwnerRejected  int64 `json:"owner_rejected"`
	NotConfirmed   int64 `json:"not_confirmed"`
	// NotConfirmedReasons counts NotConfirmed by reason code.
	NotConfirmedReasons map[string]int64      `json:"not_confirmed_reasons,omitempty"`
	Filled              int64                 `json:"filled"`
	ChangedMeanwhile    int64                 `json:"changed_meanwhile"`
	Errored             int64                 `json:"errored"`
	HistoryFailed       int                   `json:"history_failed"`
	Changes             []coverBackfillChange `json:"changes,omitempty"`
	Unconfirmed         []coverUnconfirmed    `json:"unconfirmed,omitempty"`
	// ListsDropped counts rows past the cap of either list.
	ListsDropped int `json:"lists_dropped,omitempty"`
}

type coverBackfillRun struct {
	store      descBackfillReads
	covers     coverStore
	newClient  func() audibleIdentitySearcher
	items      kindItemsFunc
	checkpoint func(state any) error
	writer     *repairs.Writer
	log        logger.LevelLogger
	dry        bool
	limit      int64
	workers    int

	// lookupFails and saveFails are failures in a row, one per host.
	lookupFails, saveFails atomic.Int64

	scanned, hasCover, noASIN, retired, locked, manualOnly, overLimit,
	lookups, notOnAudible, noImage, rejected, filled, meanwhile, errored atomic.Int64

	mu          sync.Mutex
	changes     []coverBackfillChange
	unconfirmed []coverUnconfirmed
	reasons     map[string]int64
	dropped     int
}

func coverBackfillWorkers(n int) int {
	if n <= 0 {
		n = coverBackfillDefaultWorkers
	}
	return min(n, coverBackfillMaxWorkers)
}

// coverBackfillParallelism is the book pool (rule R4).
func coverBackfillParallelism(workers int) tasks.Parallelism {
	return tasks.Fixed(workers, "Audible's token bucket is the throttle; workers param, default 4, clamped 1..8; each worker takes a disjoint book")
}

// coverBackfillCore is the body of the op.
func coverBackfillCore(ctx context.Context, params coverBackfillParams, env coverBackfillEnv) (coverBackfillResult, error) {
	run := &coverBackfillRun{
		store:      env.Store,
		covers:     env.Covers,
		newClient:  env.NewClient,
		items:      env.Items,
		checkpoint: env.Checkpoint,
		log:        logger.New("cover-backfill"),
		dry:        !env.Live,
		limit:      int64(max(params.Limit, 0)),
		workers:    coverBackfillWorkers(params.Workers),
		reasons:    map[string]int64{},
	}
	if env.Live {
		run.writer = repairs.NewWriter(env.Writer, env.Writer, coverHistorySource, coverHistoryChangeType, coverHistoryBatch)
	}
	cursor := params.AfterBookID
	if len(params.BookIDs) == 0 && env.Restore != nil {
		var cp coverBackfillCheckpoint
		if ok, err := env.Restore(&cp); err != nil {
			run.log.Warn("reading the checkpoint failed; starting from the params: %s", logger.SanitizeLogValue(err.Error()))
		} else if ok {
			cursor = cp.AfterBookID
		}
	}
	run.log.Info("starting: dry_run=%t workers=%d limit=%d book_ids=%d resume_after=%s",
		run.dry, run.workers, params.Limit, len(params.BookIDs), logger.SanitizeLogValue(cursor))

	var err error
	if len(params.BookIDs) > 0 {
		err = run.runBookIDs(ctx, params.BookIDs)
	} else {
		err = run.runLibrary(ctx, cursor)
	}
	res := run.result()
	run.log.Info("finished (dry_run=%t): %s; err=%v", run.dry, run.summary(), err)
	return res, err
}

func (r *coverBackfillRun) summary() string {
	verb := "covers added"
	if r.dry {
		verb = "covers it would add"
	}
	r.mu.Lock()
	notConfirmed := r.notConfirmedLocked()
	r.mu.Unlock()
	return fmt.Sprintf("scanned %d, lookups %d, %s %d, product does not match the book %d, no audible cover %d, not on audible %d, errored %d",
		r.scanned.Load(), r.lookups.Load(), verb, r.filled.Load(), notConfirmed, r.noImage.Load(), r.notOnAudible.Load(), r.errored.Load())
}

func (r *coverBackfillRun) notConfirmedLocked() int64 {
	var n int64
	for _, c := range r.reasons {
		n += c
	}
	return n
}

func (r *coverBackfillRun) result() coverBackfillResult {
	historyFailed := 0
	if r.writer != nil {
		historyFailed = r.writer.HistoryFailed()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return coverBackfillResult{
		DryRun: r.dry, Scanned: r.scanned.Load(),
		SkippedHasCover: r.hasCover.Load(), SkippedNoASIN: r.noASIN.Load(), SkippedRetired: r.retired.Load(),
		SkippedLocked: r.locked.Load(), SkippedManualOnly: r.manualOnly.Load(), SkippedLimit: r.overLimit.Load(),
		Lookups: r.lookups.Load(), NotOnAudible: r.notOnAudible.Load(), NoAudibleCover: r.noImage.Load(),
		OwnerRejected: r.rejected.Load(), NotConfirmed: r.notConfirmedLocked(), NotConfirmedReasons: maps.Clone(r.reasons),
		Filled: r.filled.Load(), ChangedMeanwhile: r.meanwhile.Load(), Errored: r.errored.Load(), HistoryFailed: historyFailed,
		Changes: r.changes, Unconfirmed: r.unconfirmed, ListsDropped: r.dropped,
	}
}

// counted tallies one fill (or, in preview, would-be fill).
func (r *coverBackfillRun) counted(c coverBackfillChange) {
	r.filled.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.changes) >= coverBackfillSampleCap {
		r.dropped++
		return
	}
	r.changes = append(r.changes, c)
}

// refuse tallies a book whose ASIN's product is not confirmed to be it.
func (r *coverBackfillRun) refuse(reason, detail string, u coverUnconfirmed) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reasons[reason]++
	if len(r.unconfirmed) >= coverBackfillSampleCap {
		r.dropped++
		return
	}
	u.Reason = detail
	r.unconfirmed = append(r.unconfirmed, u)
}

func (r *coverBackfillRun) runBooks(ctx context.Context, books []database.Book, offset, total int) error {
	return r.items(ctx, coverBackfillParallelism(r.workers), len(books), kindItemsOptions{
		ProgressBase: offset, ProgressTotal: total,
		Label: func(i, t int) string { return fmt.Sprintf("Books %d/%d (%s)", offset+i+1, t, r.summary()) },
	}, func(ctx context.Context, i int) error { return r.processBook(ctx, books[i]) })
}

func (r *coverBackfillRun) runLibrary(ctx context.Context, cursor string) error {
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
		page, err := r.store.GetAllBooksFullFrom(cursor, coverBackfillPageSize)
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
		if err := r.checkpoint(coverBackfillCheckpoint{AfterBookID: cursor}); err != nil {
			r.log.Warn("checkpoint at %s failed: %s", logger.SanitizeLogValue(cursor), logger.SanitizeLogValue(err.Error()))
		}
		if r.limit > 0 && r.lookups.Load() >= r.limit {
			return nil
		}
	}
}

func (r *coverBackfillRun) runBookIDs(ctx context.Context, ids []string) error {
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

// confirmCover reports whether the product under the book's own ASIN is the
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
func confirmCover(f asinBookFacts, id metadata.AudibleIdentity) (ok bool, reason, detail string) {
	f.Authors = splitCredits(f.Authors)
	want := float64(id.RuntimeMin) * 60
	if want > 0 && math.Abs(float64(f.RuntimeSec)-2*want) <= doubledRuntimeRatio*2*want {
		f.RuntimeSec /= 2
	}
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

// processBook is one book. It returns an error only for cancellation or an
// outage; every per-book outcome is counted and returns nil.
func (r *coverBackfillRun) processBook(ctx context.Context, b database.Book) error {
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
	case bookHasCover(&b):
		r.hasCover.Add(1)
		return nil
	case asin == "":
		r.noASIN.Add(1)
		return nil
	case r.covers.Has(b.ID):
		r.hasCover.Add(1)
		return nil
	}
	locks, err := database.LoadFieldLocks(r.store, b.ID)
	if err != nil {
		r.bookError(b.ID, "read field locks", err)
		return nil
	}
	if locks.Locked(database.FieldKeyCoverURL) {
		r.locked.Add(1)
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
	listed := coverUnconfirmed{BookID: b.ID, Title: b.Title, ASIN: asin}
	// Without a title and an author there is nothing to confirm the ASIN by.
	switch {
	case title == "":
		r.refuse(coverReasonNoTitle, coverReasonNoTitle, listed)
		return nil
	case len(authors) == 0:
		r.refuse(coverReasonNoAuthor, coverReasonNoAuthor, listed)
		return nil
	}
	if n := r.lookups.Add(1); r.limit > 0 && n > r.limit {
		r.lookups.Add(-1)
		r.overLimit.Add(1)
		return nil
	}

	id, err := r.newClient().LookupIdentityByASIN(ctx, asin)
	if err != nil {
		return r.hostError(ctx, b.ID, "Audible ASIN lookup", err, &r.lookupFails)
	}
	r.lookupFails.Store(0)
	// The product must be the one asked for: Audible can answer an old ASIN
	// with its replacement.
	if id == nil || !strings.EqualFold(strings.TrimSpace(id.ASIN), asin) {
		r.notOnAudible.Add(1)
		return nil
	}
	if candidateManualOnly(*id) {
		r.manualOnly.Add(1)
		return nil
	}
	cover := strings.TrimSpace(id.CoverURL)
	if cover == "" {
		r.noImage.Add(1)
		return nil
	}
	facts, err := loadBookFacts(r.store, &b, title, authors)
	if err != nil {
		r.bookError(b.ID, "read book facts", err)
		return nil
	}
	if ok, reason, detail := confirmCover(facts, *id); !ok {
		listed.AudibleTitle = id.Title
		r.refuse(reason, detail, listed)
		return nil
	}
	isbn := normISBN13(id.ISBN)
	rejected, err := audibleRecordRejected(r.store, b.ID, id.Title, asin, isbn)
	if err != nil {
		r.bookError(b.ID, "read owner rejections", err)
		return nil
	}
	if rejected {
		r.rejected.Add(1)
		return nil
	}
	change := coverBackfillChange{BookID: b.ID, Title: b.Title, ASIN: asin, AudibleTitle: id.Title, CoverURL: cover}
	if r.dry {
		r.counted(change)
		return nil
	}

	// Downloaded before the book is locked: a lock is never held across a
	// network request (holdBackfillBook).
	local, err := r.covers.Save(ctx, cover)
	switch {
	case errors.Is(err, metadata.ErrCoverTooSmall):
		r.noImage.Add(1)
		return nil
	case err != nil:
		return r.hostError(ctx, b.ID, "cover download", err, &r.saveFails)
	}
	r.saveFails.Store(0)
	return r.write(ctx, b.ID, asin, local, id.Title, isbn, change)
}

// write sets cover_url on the row as it stands under the book's lock, after
// making every check again.
func (r *coverBackfillRun) write(ctx context.Context, bookID, asin, local, audibleTitle, isbn string, change coverBackfillChange) error {
	release, gone, err := holdBackfillBook(ctx, r.store.GetBookByID, bookID)
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.bookError(bookID, "lock book", err)
		return nil
	case gone:
		r.meanwhile.Add(1)
		return nil
	}
	defer release()
	_, err = r.writer.Modify(bookID, func(fresh *database.Book) error {
		if fresh.IsRetired() || bookHasCover(fresh) || r.covers.Has(bookID) ||
			fresh.ASIN == nil || !strings.EqualFold(strings.TrimSpace(*fresh.ASIN), asin) {
			return errCoverChangedMeanwhile
		}
		l, lerr := database.LoadFieldLocks(r.store, bookID)
		if lerr != nil {
			return fmt.Errorf("read field locks: %w", lerr)
		}
		if l.Locked(database.FieldKeyCoverURL) {
			return errCoverChangedMeanwhile
		}
		rejected, rerr := audibleRecordRejected(r.store, bookID, audibleTitle, asin, isbn)
		if rerr != nil {
			return rerr
		}
		if rejected {
			return errOwnerRejectedRecord
		}
		fresh.CoverURL = &local
		return nil
	})
	switch {
	case errors.Is(err, errOwnerRejectedRecord):
		r.rejected.Add(1)
	case errors.Is(err, errCoverChangedMeanwhile):
		r.meanwhile.Add(1)
	case err != nil:
		r.bookError(bookID, "write cover", err)
	default:
		r.counted(change)
	}
	return nil
}

// hostError counts a failed request and stops the run once a host has failed
// coverBackfillMaxConsecutiveErrors times in a row.
func (r *coverBackfillRun) hostError(ctx context.Context, bookID, what string, err error, inARow *atomic.Int64) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.bookError(bookID, what, err)
	if inARow.Add(1) >= coverBackfillMaxConsecutiveErrors {
		return fmt.Errorf("%s: %d books in a row failed their %s; stopping (last: %w)",
			coverBackfillOpID, coverBackfillMaxConsecutiveErrors, what, err)
	}
	return nil
}

func (r *coverBackfillRun) bookError(bookID, what string, err error) {
	r.errored.Add(1)
	r.log.Warn("%s failed; book left alone: book_id=%s err=%s",
		what, logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(err.Error()))
}
