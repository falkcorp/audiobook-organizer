// file: internal/plugins/metafetch/description_backfill.go
// guid: 15c7477c-67e6-497f-abed-14e8edc42fd6

package metafetch

// metafetch.description-backfill: give every book with an ASIN Audible's
// full description (publisher_summary). Until PR #5323 the Audible provider
// stored merchandising_summary, a one- or two-sentence teaser, so descriptions
// filled from Audible looked cut off in Audiobookshelf, and a fill-only fetch
// never replaces a non-empty description. The owner's call (2026-12-13): Audible
// is the description source for every book it carries, so this op rewrites
// the description of every book whose ASIN Audible answers for, whatever the
// stored text was or where it came from, and fills empty ones.
//
// A book is left alone when it has no ASIN, is trashed or merged away, is a
// manual-only library (Doctor Who / Big Finish / Torchwood, owner rule), has
// its description user-locked, when Audible answers with a different product
// (a replaced ASIN), when Audible has no description, or when the stored text
// already is Audible's (compared with entities decoded and whitespace removed).
// Each write records a metadata-history row, so a book is revertable on its
// own.
//
// Rate: every lookup goes through providerhttp.Client("audible"), the token
// bucket every Audible caller shares, so the workers queue on it and cannot
// push Audible past its configured rate.
//
// Resume: ResumeContinue with an after_book_id page cursor, like
// asin-backfill. A re-run from zero is also safe: an updated book compares
// equal and is not written again.

import (
	"context"
	"errors"
	"fmt"
	"html"
	"regexp"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

const (
	descBackfillOpID = "metafetch.description-backfill"

	// descBackfillKind is rule R3's native kind for the op.
	descBackfillKind = tasks.Kind("books." + descBackfillOpID)

	descBackfillHelp = "Sets every book's description to Audible's full description, looked up by the book's own " +
		"ASIN: replaces the short teaser older fills stored, any other text, and fills empty descriptions. Skips " +
		"books with no ASIN, a locked description, trashed, merged and manual-only books, and books Audible answers " +
		"with a different product. Records history per book. Preview mode lists what would change. Params: " +
		"book_ids, limit, workers (default 4)."

	descBackfillDefaultWorkers = 4
	descBackfillMaxWorkers     = 8
	descBackfillPageSize       = 100

	// descBackfillMaxConsecutiveErrors stops the run when Audible is down.
	descBackfillMaxConsecutiveErrors = 25

	descBackfillSampleCap = 2000

	descHistorySource     = "Audible (description-backfill)"
	descHistoryChangeType = "fetched"
	descHistoryBatch      = "description-backfill-"
)

// errDescChangedMeanwhile aborts a write when the description was locked, the
// ASIN changed, or the book retired between the lookup and the write.
var errDescChangedMeanwhile = errors.New("description locked, asin changed or book retired during the lookup")

// errDescAlreadyCurrent aborts a write whose row already holds Audible's text.
var errDescAlreadyCurrent = errors.New("description already audible's")

// descBackfillReads is every read the core takes (rule R10).
type descBackfillReads interface {
	asinBackfillHelperReads
	GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error)
	GetBookByID(id string) (*database.Book, error)
	GetSeriesByID(id int) (*database.Series, error)
	CountAllBooks() (int, error)
}

// descBackfillWriter is every write the core makes: the book row and its
// history row, through repairs.Writer.
type descBackfillWriter interface {
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	RecordMetadataChange(record *database.MetadataChangeRecord) error
}

type descBackfillEnv struct {
	kindEnv
	Store     descBackfillReads
	Writer    descBackfillWriter
	NewClient func() audibleIdentitySearcher
}

type descBackfillParams struct {
	BookIDs     []string `json:"book_ids,omitempty"`
	Limit       int      `json:"limit,omitempty"`
	Workers     int      `json:"workers,omitempty"`
	AfterBookID string   `json:"after_book_id,omitempty"`
}

type descBackfillCheckpoint struct {
	AfterBookID string `json:"after_book_id"`
}

// descBackfillChange is one rewritten (or, in preview, would-be) book.
type descBackfillChange struct {
	BookID   string `json:"book_id"`
	Title    string `json:"title"`
	ASIN     string `json:"asin"`
	OldChars int    `json:"old_chars"`
	// WasTeaser marks a description that was Audible's old teaser.
	WasTeaser bool `json:"was_teaser,omitempty"`
	NewChars  int  `json:"new_chars"`
}

// descBackfillResult is the op's persisted result.
type descBackfillResult struct {
	DryRun bool `json:"dry_run"`
	// Scanned counts every book walked.
	Scanned int64 `json:"scanned"`
	// Skipped before any request.
	SkippedNoASIN     int64 `json:"skipped_no_asin"`
	SkippedRetired    int64 `json:"skipped_retired"`
	SkippedLocked     int64 `json:"skipped_locked"`
	SkippedManualOnly int64 `json:"skipped_manual_only"`
	SkippedLimit      int64 `json:"skipped_limit"`
	// Looked up on Audible.
	Lookups           int64 `json:"lookups"`
	NotOnAudible      int64 `json:"not_on_audible"`
	AlreadyCurrent    int64 `json:"already_current"`
	NoFullDescription int64 `json:"no_full_description"`
	Rewritten         int64 `json:"rewritten"`
	// Filled counts rewrites of an empty description (included in Rewritten).
	Filled           int64                `json:"filled"`
	ChangedMeanwhile int64                `json:"changed_meanwhile"`
	Errored          int64                `json:"errored"`
	HistoryFailed    int                  `json:"history_failed"`
	Changes          []descBackfillChange `json:"changes,omitempty"`
	ChangesDropped   int                  `json:"changes_dropped,omitempty"`
}

type descBackfillRun struct {
	store       descBackfillReads
	newClient   func() audibleIdentitySearcher
	items       kindItemsFunc
	checkpoint  func(state any) error
	writer      *repairs.Writer
	log         logger.LevelLogger
	dry         bool
	limit       int64
	workers     int
	consecutive atomic.Int64

	scanned, noASIN, retired, locked, manualOnly, overLimit,
	lookups, notOnAudible, alreadyCurrent, noFull, rewritten, filled, meanwhile, errored atomic.Int64

	changes chan descBackfillChange
	dropped atomic.Int64
}

func descBackfillWorkers(n int) int {
	if n <= 0 {
		n = descBackfillDefaultWorkers
	}
	return min(n, descBackfillMaxWorkers)
}

// descBackfillParallelism is the book pool (rule R4).
func descBackfillParallelism(workers int) tasks.Parallelism {
	return tasks.Fixed(workers, "Audible's token bucket is the throttle; workers param, default 4, clamped 1..8; each worker takes a disjoint book")
}

// descBackfillCore is the body of the op.
func descBackfillCore(ctx context.Context, params descBackfillParams, env descBackfillEnv) (descBackfillResult, error) {
	run := &descBackfillRun{
		store:      env.Store,
		newClient:  env.NewClient,
		items:      env.Items,
		checkpoint: env.Checkpoint,
		log:        logger.New("description-backfill"),
		dry:        !env.Live,
		limit:      int64(max(params.Limit, 0)),
		workers:    descBackfillWorkers(params.Workers),
		changes:    make(chan descBackfillChange, descBackfillSampleCap),
	}
	if env.Live {
		run.writer = repairs.NewWriter(env.Writer, env.Writer, descHistorySource, descHistoryChangeType, descHistoryBatch)
	}
	cursor := params.AfterBookID
	if len(params.BookIDs) == 0 && env.Restore != nil {
		var cp descBackfillCheckpoint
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

func (r *descBackfillRun) summary() string {
	verb := "rewritten"
	if r.dry {
		verb = "would rewrite"
	}
	return fmt.Sprintf("scanned %d, lookups %d, %s %d (filled %d), already current %d, no audible description %d, not on audible %d, errored %d",
		r.scanned.Load(), r.lookups.Load(), verb, r.rewritten.Load(), r.filled.Load(), r.alreadyCurrent.Load(), r.noFull.Load(),
		r.notOnAudible.Load(), r.errored.Load())
}

func (r *descBackfillRun) result() descBackfillResult {
	close(r.changes)
	var changes []descBackfillChange
	for c := range r.changes {
		changes = append(changes, c)
	}
	historyFailed := 0
	if r.writer != nil {
		historyFailed = r.writer.HistoryFailed()
	}
	return descBackfillResult{
		DryRun: r.dry, Scanned: r.scanned.Load(),
		SkippedNoASIN:  r.noASIN.Load(),
		SkippedRetired: r.retired.Load(), SkippedLocked: r.locked.Load(), SkippedManualOnly: r.manualOnly.Load(),
		SkippedLimit: r.overLimit.Load(), Lookups: r.lookups.Load(), NotOnAudible: r.notOnAudible.Load(),
		AlreadyCurrent: r.alreadyCurrent.Load(), NoFullDescription: r.noFull.Load(), Rewritten: r.rewritten.Load(),
		Filled:           r.filled.Load(),
		ChangedMeanwhile: r.meanwhile.Load(), Errored: r.errored.Load(), HistoryFailed: historyFailed,
		Changes: changes, ChangesDropped: int(r.dropped.Load()),
	}
}

func (r *descBackfillRun) note(c descBackfillChange) {
	select {
	case r.changes <- c:
	default:
		r.dropped.Add(1)
	}
}

func (r *descBackfillRun) runBooks(ctx context.Context, books []database.Book, offset, total int) error {
	return r.items(ctx, descBackfillParallelism(r.workers), len(books), kindItemsOptions{
		ProgressBase: offset, ProgressTotal: total,
		Label: func(i, t int) string { return fmt.Sprintf("Books %d/%d (%s)", offset+i+1, t, r.summary()) },
	}, func(ctx context.Context, i int) error { return r.processBook(ctx, books[i]) })
}

func (r *descBackfillRun) runLibrary(ctx context.Context, cursor string) error {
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
		page, err := r.store.GetAllBooksFullFrom(cursor, descBackfillPageSize)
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
		if err := r.checkpoint(descBackfillCheckpoint{AfterBookID: cursor}); err != nil {
			r.log.Warn("checkpoint at %s failed: %s", logger.SanitizeLogValue(cursor), logger.SanitizeLogValue(err.Error()))
		}
		if r.limit > 0 && r.lookups.Load() >= r.limit {
			return nil
		}
	}
}

func (r *descBackfillRun) runBookIDs(ctx context.Context, ids []string) error {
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

// processBook is one book. It returns an error only for cancellation or an
// Audible outage; every per-book outcome is counted and returns nil.
func (r *descBackfillRun) processBook(ctx context.Context, b database.Book) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.scanned.Add(1)
	asin := ""
	if b.ASIN != nil {
		asin = strings.TrimSpace(*b.ASIN)
	}
	stored := ""
	if b.Description != nil {
		stored = strings.TrimSpace(*b.Description)
	}
	switch {
	case b.IsRetired():
		r.retired.Add(1)
		return nil
	case asin == "":
		r.noASIN.Add(1)
		return nil
	}
	locks, err := database.LoadFieldLocks(r.store, b.ID)
	if err != nil {
		r.bookError(b.ID, "read field locks", err)
		return nil
	}
	if locks.Locked(database.FieldKeyDescription) {
		r.locked.Add(1)
		return nil
	}
	if skip, err := bookManualOnly(r.store, &b, b.Title); err != nil {
		r.bookError(b.ID, "owner-manual check", err)
		return nil
	} else if skip {
		r.manualOnly.Add(1)
		return nil
	}
	if n := r.lookups.Add(1); r.limit > 0 && n > r.limit {
		r.lookups.Add(-1)
		r.overLimit.Add(1)
		return nil
	}

	id, err := r.newClient().LookupIdentityByASIN(ctx, asin)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.bookError(b.ID, "Audible ASIN lookup", err)
		if r.consecutive.Add(1) >= descBackfillMaxConsecutiveErrors {
			return fmt.Errorf("%s: %d books in a row failed their Audible lookup; stopping (last: %w)",
				descBackfillOpID, descBackfillMaxConsecutiveErrors, err)
		}
		return nil
	}
	r.consecutive.Store(0)
	// The product must be the one asked for: Audible can answer an old ASIN
	// with its replacement, whose text is not this book's.
	if id == nil || !strings.EqualFold(strings.TrimSpace(id.ASIN), asin) {
		r.notOnAudible.Add(1)
		return nil
	}
	if candidateManualOnly(*id) {
		r.manualOnly.Add(1)
		return nil
	}
	full := strings.TrimSpace(id.Description)
	if full == "" {
		r.noFull.Add(1)
		return nil
	}
	if sameText(stored, full) {
		r.alreadyCurrent.Add(1)
		return nil
	}
	change := descBackfillChange{BookID: b.ID, Title: b.Title, ASIN: asin,
		OldChars: utf8.RuneCountInString(stored), NewChars: utf8.RuneCountInString(full),
		WasTeaser: isAudibleTeaser(stored, id.Teaser)}
	if r.dry {
		r.counted(change)
		return nil
	}
	release, gone, err := holdBackfillBook(ctx, r.store.GetBookByID, b.ID)
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.bookError(b.ID, "lock book", err)
		return nil
	case gone:
		r.meanwhile.Add(1)
		return nil
	}
	defer release()
	_, err = r.writer.Modify(b.ID, func(fresh *database.Book) error {
		if fresh.IsRetired() || fresh.ASIN == nil || !strings.EqualFold(strings.TrimSpace(*fresh.ASIN), asin) {
			return errDescChangedMeanwhile
		}
		if fresh.Description != nil && sameText(*fresh.Description, full) {
			return errDescAlreadyCurrent
		}
		l, lerr := database.LoadFieldLocks(r.store, b.ID)
		if lerr != nil {
			return fmt.Errorf("read field locks: %w", lerr)
		}
		if l.Locked(database.FieldKeyDescription) {
			return errDescChangedMeanwhile
		}
		v := full
		fresh.Description = &v
		return nil
	})
	switch {
	case errors.Is(err, errDescAlreadyCurrent):
		r.alreadyCurrent.Add(1)
	case errors.Is(err, errDescChangedMeanwhile):
		r.meanwhile.Add(1)
	case err != nil:
		r.bookError(b.ID, "write description", err)
	default:
		r.counted(change)
	}
	return nil
}

// counted tallies one rewrite (or, in preview, would-be rewrite).
func (r *descBackfillRun) counted(c descBackfillChange) {
	r.rewritten.Add(1)
	if c.OldChars == 0 {
		r.filled.Add(1)
	}
	r.note(c)
}

// sameText reports whether two descriptions are the same text up to entity
// encoding, tags and whitespace.
func sameText(a, b string) bool {
	return squashText(a) == squashText(b)
}

func (r *descBackfillRun) bookError(bookID, what string, err error) {
	r.errored.Add(1)
	r.log.Warn("%s failed; book left alone: book_id=%s err=%s",
		what, logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(err.Error()))
}

// isAudibleTeaser reports whether stored is Audible's teaser text (the
// result's was_teaser). The old
// provider deleted HTML tags inline and kept entities; the teaser is now
// plain text with paragraph breaks and decoded entities. Comparing with
// entities decoded and every space removed makes those two forms equal while
// any real edit still differs.
func isAudibleTeaser(stored, teaser string) bool {
	t := squashText(teaser)
	return t != "" && squashText(stored) == t
}

// htmlTagPattern matches one HTML tag.
var htmlTagPattern = regexp.MustCompile(`<[^>]*>`)

func squashText(s string) string {
	s = html.UnescapeString(htmlTagPattern.ReplaceAllString(s, ""))
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}
