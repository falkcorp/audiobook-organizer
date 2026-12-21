// file: internal/plugins/metafetch/genre_backfill.go
// guid: aecc8754-de7b-4afe-9bcc-020806ed4c92

package metafetch

// metafetch.genre-backfill: give every book with an ASIN Audible's genres. The
// Audible provider set no genre until 2026-12-16 (its categories were kept
// only as lower-cased book tags), and the Audiobookshelf feed lists the
// book's genre field, so Audiobookshelf showed no genre for 34,152 of 34,166
// books. Like the description backfill (owner rule 2026-12-13: Audible is the
// source for every book it carries), this op sets the genre field of every
// book whose ASIN Audible answers for to the top of each of its category
// ladders ("Science Fiction & Fantasy; Teen & Young Adult"), whatever the
// stored value was, and fills empty ones.
//
// A book is left alone when it has no ASIN, is trashed or merged away, is a
// manual-only library (Doctor Who / Big Finish / Torchwood, owner rule), has
// its genre user-locked, when Audible answers with a different product (a
// replaced ASIN), when Audible lists no category, or when the stored value
// already names the same genres (case and order ignored). Each write records
// a metadata-history row, so a book is revertable on its own.
//
// Rate, resume and workers are the description backfill's: every lookup goes
// through providerhttp.Client("audible"), the token bucket every Audible
// caller shares; ResumeContinue with an after_book_id page cursor.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

const (
	genreBackfillOpID = "metafetch.genre-backfill"

	// genreBackfillKind is rule R3's native kind for the op.
	genreBackfillKind = tasks.Kind("books." + genreBackfillOpID)

	genreBackfillHelp = "Sets every book's genre to Audible's genres (the top of each Audible category), looked up " +
		"by the book's own ASIN: replaces any other stored genre and fills empty ones, so Audiobookshelf lists them. " +
		"Skips books with no ASIN, a locked genre, trashed, merged and manual-only books, books Audible answers with " +
		"a different product, and books Audible lists no category for. Records history per book. Preview mode lists " +
		"what would change. Params: book_ids, limit, workers (default 4)."

	genreBackfillDefaultWorkers = 4
	genreBackfillMaxWorkers     = 8
	genreBackfillPageSize       = 100

	// genreBackfillMaxConsecutiveErrors stops the run when Audible is down.
	genreBackfillMaxConsecutiveErrors = 25

	genreBackfillSampleCap = 2000

	genreHistorySource     = "Audible (genre-backfill)"
	genreHistoryChangeType = "fetched"
	genreHistoryBatch      = "genre-backfill-"
)

// errGenreChangedMeanwhile aborts a write when the genre was locked, the
// ASIN changed, or the book retired between the lookup and the write.
var errGenreChangedMeanwhile = errors.New("genre locked, asin changed or book retired during the lookup")

// errGenreAlreadyCurrent aborts a write whose row already holds Audible's genres.
var errGenreAlreadyCurrent = errors.New("genre already audible's")

// genreBackfillReads is every read the core takes (rule R10).
type genreBackfillReads interface {
	asinBackfillHelperReads
	GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error)
	GetBookByID(id string) (*database.Book, error)
	GetSeriesByID(id int) (*database.Series, error)
	CountAllBooks() (int, error)
}

// genreBackfillWriter is every write the core makes: the book row and its
// history row, through repairs.Writer.
type genreBackfillWriter interface {
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	RecordMetadataChange(record *database.MetadataChangeRecord) error
}

type genreBackfillEnv struct {
	kindEnv
	Store     genreBackfillReads
	Writer    genreBackfillWriter
	NewClient func() audibleIdentitySearcher
}

type genreBackfillParams struct {
	BookIDs     []string `json:"book_ids,omitempty"`
	Limit       int      `json:"limit,omitempty"`
	Workers     int      `json:"workers,omitempty"`
	AfterBookID string   `json:"after_book_id,omitempty"`
}

type genreBackfillCheckpoint struct {
	AfterBookID string `json:"after_book_id"`
}

// genreBackfillChange is one rewritten (or, in preview, would-be) book.
type genreBackfillChange struct {
	BookID string `json:"book_id"`
	Title  string `json:"title"`
	ASIN   string `json:"asin"`
	Old    string `json:"old,omitempty"`
	New    string `json:"new"`
}

// genreBackfillResult is the op's persisted result.
type genreBackfillResult struct {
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
	Lookups        int64 `json:"lookups"`
	NotOnAudible   int64 `json:"not_on_audible"`
	AlreadyCurrent int64 `json:"already_current"`
	NoGenre        int64 `json:"no_genre"`
	Rewritten      int64 `json:"rewritten"`
	// Filled counts rewrites of an empty genre (included in Rewritten).
	Filled           int64                 `json:"filled"`
	ChangedMeanwhile int64                 `json:"changed_meanwhile"`
	Errored          int64                 `json:"errored"`
	HistoryFailed    int                   `json:"history_failed"`
	Changes          []genreBackfillChange `json:"changes,omitempty"`
	ChangesDropped   int                   `json:"changes_dropped,omitempty"`
}

type genreBackfillRun struct {
	store       genreBackfillReads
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
	lookups, notOnAudible, alreadyCurrent, noGenre, rewritten, filled, meanwhile, errored atomic.Int64

	changes chan genreBackfillChange
	dropped atomic.Int64
}

func genreBackfillWorkers(n int) int {
	if n <= 0 {
		n = genreBackfillDefaultWorkers
	}
	return min(n, genreBackfillMaxWorkers)
}

// genreBackfillParallelism is the book pool (rule R4).
func genreBackfillParallelism(workers int) tasks.Parallelism {
	return tasks.Fixed(workers, "Audible's token bucket is the throttle; workers param, default 4, clamped 1..8; each worker takes a disjoint book")
}

// genreBackfillCore is the body of the op.
func genreBackfillCore(ctx context.Context, params genreBackfillParams, env genreBackfillEnv) (genreBackfillResult, error) {
	run := &genreBackfillRun{
		store:      env.Store,
		newClient:  env.NewClient,
		items:      env.Items,
		checkpoint: env.Checkpoint,
		log:        logger.New("genre-backfill"),
		dry:        !env.Live,
		limit:      int64(max(params.Limit, 0)),
		workers:    genreBackfillWorkers(params.Workers),
		changes:    make(chan genreBackfillChange, genreBackfillSampleCap),
	}
	if env.Live {
		run.writer = repairs.NewWriter(env.Writer, env.Writer, genreHistorySource, genreHistoryChangeType, genreHistoryBatch)
	}
	cursor := params.AfterBookID
	if len(params.BookIDs) == 0 && env.Restore != nil {
		var cp genreBackfillCheckpoint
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

func (r *genreBackfillRun) summary() string {
	verb := "rewritten"
	if r.dry {
		verb = "would rewrite"
	}
	return fmt.Sprintf("scanned %d, lookups %d, %s %d (filled %d), already current %d, no audible genre %d, not on audible %d, errored %d",
		r.scanned.Load(), r.lookups.Load(), verb, r.rewritten.Load(), r.filled.Load(), r.alreadyCurrent.Load(), r.noGenre.Load(),
		r.notOnAudible.Load(), r.errored.Load())
}

func (r *genreBackfillRun) result() genreBackfillResult {
	close(r.changes)
	var changes []genreBackfillChange
	for c := range r.changes {
		changes = append(changes, c)
	}
	historyFailed := 0
	if r.writer != nil {
		historyFailed = r.writer.HistoryFailed()
	}
	return genreBackfillResult{
		DryRun: r.dry, Scanned: r.scanned.Load(),
		SkippedNoASIN:  r.noASIN.Load(),
		SkippedRetired: r.retired.Load(), SkippedLocked: r.locked.Load(), SkippedManualOnly: r.manualOnly.Load(),
		SkippedLimit: r.overLimit.Load(), Lookups: r.lookups.Load(), NotOnAudible: r.notOnAudible.Load(),
		AlreadyCurrent: r.alreadyCurrent.Load(), NoGenre: r.noGenre.Load(), Rewritten: r.rewritten.Load(),
		Filled:           r.filled.Load(),
		ChangedMeanwhile: r.meanwhile.Load(), Errored: r.errored.Load(), HistoryFailed: historyFailed,
		Changes: changes, ChangesDropped: int(r.dropped.Load()),
	}
}

func (r *genreBackfillRun) note(c genreBackfillChange) {
	select {
	case r.changes <- c:
	default:
		r.dropped.Add(1)
	}
}

func (r *genreBackfillRun) runBooks(ctx context.Context, books []database.Book, offset, total int) error {
	return r.items(ctx, genreBackfillParallelism(r.workers), len(books), kindItemsOptions{
		ProgressBase: offset, ProgressTotal: total,
		Label: func(i, t int) string { return fmt.Sprintf("Books %d/%d (%s)", offset+i+1, t, r.summary()) },
	}, func(ctx context.Context, i int) error { return r.processBook(ctx, books[i]) })
}

func (r *genreBackfillRun) runLibrary(ctx context.Context, cursor string) error {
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
		page, err := r.store.GetAllBooksFullFrom(cursor, genreBackfillPageSize)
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
		if err := r.checkpoint(genreBackfillCheckpoint{AfterBookID: cursor}); err != nil {
			r.log.Warn("checkpoint at %s failed: %s", logger.SanitizeLogValue(cursor), logger.SanitizeLogValue(err.Error()))
		}
		if r.limit > 0 && r.lookups.Load() >= r.limit {
			return nil
		}
	}
}

func (r *genreBackfillRun) runBookIDs(ctx context.Context, ids []string) error {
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
func (r *genreBackfillRun) processBook(ctx context.Context, b database.Book) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.scanned.Add(1)
	asin := ""
	if b.ASIN != nil {
		asin = strings.TrimSpace(*b.ASIN)
	}
	stored := ""
	if b.Genre != nil {
		stored = strings.TrimSpace(*b.Genre)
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
	if locks.Locked(database.FieldKeyGenre) {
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
		if r.consecutive.Add(1) >= genreBackfillMaxConsecutiveErrors {
			return fmt.Errorf("%s: %d books in a row failed their Audible lookup; stopping (last: %w)",
				genreBackfillOpID, genreBackfillMaxConsecutiveErrors, err)
		}
		return nil
	}
	r.consecutive.Store(0)
	// The product must be the one asked for: Audible can answer an old ASIN
	// with its replacement, whose categories need not be this book's.
	if id == nil || !strings.EqualFold(strings.TrimSpace(id.ASIN), asin) {
		r.notOnAudible.Add(1)
		return nil
	}
	if candidateManualOnly(*id) {
		r.manualOnly.Add(1)
		return nil
	}
	genre := util.JoinGenres(id.Genres)
	if genre == "" {
		r.noGenre.Add(1)
		return nil
	}
	if sameGenres(stored, genre) {
		r.alreadyCurrent.Add(1)
		return nil
	}
	change := genreBackfillChange{BookID: b.ID, Title: b.Title, ASIN: asin, Old: stored, New: genre}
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
			return errGenreChangedMeanwhile
		}
		if fresh.Genre != nil && sameGenres(*fresh.Genre, genre) {
			return errGenreAlreadyCurrent
		}
		l, lerr := database.LoadFieldLocks(r.store, b.ID)
		if lerr != nil {
			return fmt.Errorf("read field locks: %w", lerr)
		}
		if l.Locked(database.FieldKeyGenre) {
			return errGenreChangedMeanwhile
		}
		v := genre
		fresh.Genre = &v
		return nil
	})
	switch {
	case errors.Is(err, errGenreAlreadyCurrent):
		r.alreadyCurrent.Add(1)
	case errors.Is(err, errGenreChangedMeanwhile):
		r.meanwhile.Add(1)
	case err != nil:
		r.bookError(b.ID, "write genre", err)
	default:
		r.counted(change)
	}
	return nil
}

// counted tallies one rewrite (or, in preview, would-be rewrite).
func (r *genreBackfillRun) counted(c genreBackfillChange) {
	r.rewritten.Add(1)
	if c.Old == "" {
		r.filled.Add(1)
	}
	r.note(c)
}

// sameGenres reports whether two genre values list the same genres, case
// and order ignored (util.SplitGenres reads both).
func sameGenres(a, b string) bool {
	set := func(raw string) map[string]bool {
		m := map[string]bool{}
		for _, g := range util.SplitGenres(raw) {
			m[strings.ToLower(g)] = true
		}
		return m
	}
	x, y := set(a), set(b)
	if len(x) != len(y) {
		return false
	}
	for g := range x {
		if !y[g] {
			return false
		}
	}
	return true
}

func (r *genreBackfillRun) bookError(bookID, what string, err error) {
	r.errored.Add(1)
	r.log.Warn("%s failed; book left alone: book_id=%s err=%s",
		what, logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(err.Error()))
}
