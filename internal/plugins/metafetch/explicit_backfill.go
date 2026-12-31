// file: internal/plugins/metafetch/explicit_backfill.go
// guid: 432ac65d-8505-4a3e-a3b0-4d3a71294d1a

package metafetch

// metafetch.explicit-backfill: give every book with an ASIN Audible's
// explicit-content flag (is_adult_product). Books carry an Explicit flag since
// 2026-12-16 (internal/audience: other users see no explicit book until they
// opt in), set on a metadata fetch; books fetched before then have none, and
// the cached candidates predate the field, so this op asks Audible again by
// the book's own ASIN.
//
// A book is left alone when it has no ASIN, is trashed or merged away, is a
// manual-only library (Doctor Who / Big Finish / Torchwood, owner rule), when
// the owner set its explicit flag by hand (ExplicitSetBy "owner": Audible
// never overrides that), when Audible answers with a different product (a
// replaced ASIN) or does not say, or when the stored flag already matches.
// Each write records a metadata-history row, so a book is revertable on its
// own. The write keeps the book's updated_at when the writer can, so the flag
// alone does not make the tag writer rewrite the book's files.
//
// Rate, resume and workers are the genre backfill's: every lookup goes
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
)

const (
	explicitBackfillOpID = "metafetch.explicit-backfill"

	// explicitBackfillKind is rule R3's native kind for the op.
	explicitBackfillKind = tasks.Kind("books." + explicitBackfillOpID)

	explicitBackfillHelp = "Sets every book's explicit flag to Audible's adult-content flag, looked up by the book's own " +
		"ASIN, so books Audible marks explicit are hidden from users who have not opted in. Skips books with no ASIN, " +
		"books whose flag the owner set by hand, trashed, merged and manual-only books, books Audible answers with a " +
		"different product, and books Audible gives no flag for. A book Audible marks explicit passes the mark to the " +
		"other copies of the same book in its version group (same ASIN, or no ASIN and the same title and author). " +
		"Records history per book. Preview mode lists what " +
		"would change. Params: book_ids, limit, workers (default 4)."

	explicitBackfillDefaultWorkers = 4
	explicitBackfillMaxWorkers     = 8
	explicitBackfillPageSize       = 100

	// explicitBackfillMaxConsecutiveErrors stops the run when Audible is down.
	explicitBackfillMaxConsecutiveErrors = 25

	explicitBackfillSampleCap = 2000

	explicitHistorySource     = "Audible (explicit-backfill)"
	explicitHistoryChangeType = "fetched"
	explicitHistoryBatch      = "explicit-backfill-"
)

// errExplicitChangedMeanwhile aborts a write when the owner set the flag, the
// ASIN changed, or the book retired between the lookup and the write.
var errExplicitChangedMeanwhile = errors.New("owner set the flag, asin changed or book retired during the lookup")

// errExplicitAlreadyCurrent aborts a write whose row already holds Audible's flag.
var errExplicitAlreadyCurrent = errors.New("explicit flag already audible's")

// explicitBackfillReads is every read the core takes (rule R10).
type explicitBackfillReads interface {
	asinBackfillHelperReads
	GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error)
	GetBookByID(id string) (*database.Book, error)
	versionGroupReads
	GetSeriesByID(id int) (*database.Series, error)
	CountAllBooks() (int, error)
}

// versionGroupReads lets explicit-backfill give a flag to the other copies of
// the same work (spreadToGroup).
type versionGroupReads interface {
	GetBooksByVersionGroup(groupID string) ([]database.Book, error)
}

// explicitBackfillWriter is every write the core makes: the book row and its
// history row, through repairs.Writer.
type explicitBackfillWriter interface {
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	RecordMetadataChange(record *database.MetadataChangeRecord) error
}

type explicitBackfillEnv struct {
	kindEnv
	Store     explicitBackfillReads
	Writer    explicitBackfillWriter
	NewClient func() audibleIdentitySearcher
}

type explicitBackfillParams struct {
	BookIDs     []string `json:"book_ids,omitempty"`
	Limit       int      `json:"limit,omitempty"`
	Workers     int      `json:"workers,omitempty"`
	AfterBookID string   `json:"after_book_id,omitempty"`
}

type explicitBackfillCheckpoint struct {
	AfterBookID string `json:"after_book_id"`
}

// explicitBackfillChange is one rewritten (or, in preview, would-be) book.
type explicitBackfillChange struct {
	BookID string `json:"book_id"`
	Title  string `json:"title"`
	ASIN   string `json:"asin"`
	Old    *bool  `json:"old,omitempty"`
	New    bool   `json:"new"`
	// SpreadFrom names the book whose Audible flag this row took: a version
	// group member with no lookup of its own (see database.ExplicitSpreadTargets).
	SpreadFrom string `json:"spread_from,omitempty"`
}

// explicitBackfillResult is the op's persisted result.
type explicitBackfillResult struct {
	DryRun bool `json:"dry_run"`
	// Scanned counts every book walked.
	Scanned int64 `json:"scanned"`
	// Skipped before any request.
	SkippedNoASIN     int64 `json:"skipped_no_asin"`
	SkippedRetired    int64 `json:"skipped_retired"`
	SkippedOwnerSet   int64 `json:"skipped_owner_set"`
	SkippedManualOnly int64 `json:"skipped_manual_only"`
	SkippedLimit      int64 `json:"skipped_limit"`
	// Looked up on Audible.
	Lookups        int64 `json:"lookups"`
	NotOnAudible   int64 `json:"not_on_audible"`
	AlreadyCurrent int64 `json:"already_current"`
	NoFlag         int64 `json:"no_flag"`
	Rewritten      int64 `json:"rewritten"`
	// Filled counts writes to a book with no flag yet (included in Rewritten).
	Filled int64 `json:"filled"`
	// Spread counts version-group members marked explicit from another
	// member's Audible flag (included in Rewritten).
	Spread           int64                    `json:"spread"`
	ChangedMeanwhile int64                    `json:"changed_meanwhile"`
	Errored          int64                    `json:"errored"`
	HistoryFailed    int                      `json:"history_failed"`
	Changes          []explicitBackfillChange `json:"changes,omitempty"`
	ChangesDropped   int                      `json:"changes_dropped,omitempty"`
}

type explicitBackfillRun struct {
	store       explicitBackfillReads
	newClient   func() audibleIdentitySearcher
	items       kindItemsFunc
	checkpoint  func(state any) error
	writer      *repairs.Writer
	log         logger.LevelLogger
	dry         bool
	limit       int64
	workers     int
	consecutive atomic.Int64

	scanned, noASIN, retired, ownerSet, manualOnly, overLimit,
	lookups, notOnAudible, alreadyCurrent, noFlag, rewritten, filled, spread, meanwhile, errored atomic.Int64

	changes chan explicitBackfillChange
	dropped atomic.Int64
}

func explicitBackfillWorkers(n int) int {
	if n <= 0 {
		n = explicitBackfillDefaultWorkers
	}
	return min(n, explicitBackfillMaxWorkers)
}

// explicitBackfillParallelism is the book pool (rule R4).
func explicitBackfillParallelism(workers int) tasks.Parallelism {
	return tasks.Fixed(workers, "Audible's token bucket is the throttle; workers param, default 4, clamped 1..8; each worker takes a disjoint book")
}

// explicitBackfillCore is the body of the op.
func explicitBackfillCore(ctx context.Context, params explicitBackfillParams, env explicitBackfillEnv) (explicitBackfillResult, error) {
	run := &explicitBackfillRun{
		store:      env.Store,
		newClient:  env.NewClient,
		items:      env.Items,
		checkpoint: env.Checkpoint,
		log:        logger.New("explicit-backfill"),
		dry:        !env.Live,
		limit:      int64(max(params.Limit, 0)),
		workers:    explicitBackfillWorkers(params.Workers),
		changes:    make(chan explicitBackfillChange, explicitBackfillSampleCap),
	}
	if env.Live {
		run.writer = repairs.NewWriter(keepUpdatedAt(env.Writer), env.Writer, explicitHistorySource, explicitHistoryChangeType, explicitHistoryBatch)
	}
	cursor := params.AfterBookID
	if len(params.BookIDs) == 0 && env.Restore != nil {
		var cp explicitBackfillCheckpoint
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

func (r *explicitBackfillRun) summary() string {
	verb := "rewritten"
	if r.dry {
		verb = "would rewrite"
	}
	return fmt.Sprintf("scanned %d, lookups %d, %s %d (filled %d, from a group copy %d), already current %d, no audible flag %d, not on audible %d, errored %d",
		r.scanned.Load(), r.lookups.Load(), verb, r.rewritten.Load(), r.filled.Load(), r.spread.Load(), r.alreadyCurrent.Load(), r.noFlag.Load(),
		r.notOnAudible.Load(), r.errored.Load())
}

func (r *explicitBackfillRun) result() explicitBackfillResult {
	close(r.changes)
	var changes []explicitBackfillChange
	for c := range r.changes {
		changes = append(changes, c)
	}
	historyFailed := 0
	if r.writer != nil {
		historyFailed = r.writer.HistoryFailed()
	}
	return explicitBackfillResult{
		DryRun: r.dry, Scanned: r.scanned.Load(),
		SkippedNoASIN:  r.noASIN.Load(),
		SkippedRetired: r.retired.Load(), SkippedOwnerSet: r.ownerSet.Load(), SkippedManualOnly: r.manualOnly.Load(),
		SkippedLimit: r.overLimit.Load(), Lookups: r.lookups.Load(), NotOnAudible: r.notOnAudible.Load(),
		AlreadyCurrent: r.alreadyCurrent.Load(), NoFlag: r.noFlag.Load(), Rewritten: r.rewritten.Load(),
		Filled:           r.filled.Load(),
		Spread:           r.spread.Load(),
		ChangedMeanwhile: r.meanwhile.Load(), Errored: r.errored.Load(), HistoryFailed: historyFailed,
		Changes: changes, ChangesDropped: int(r.dropped.Load()),
	}
}

func (r *explicitBackfillRun) note(c explicitBackfillChange) {
	select {
	case r.changes <- c:
	default:
		r.dropped.Add(1)
	}
}

func (r *explicitBackfillRun) runBooks(ctx context.Context, books []database.Book, offset, total int) error {
	return r.items(ctx, explicitBackfillParallelism(r.workers), len(books), kindItemsOptions{
		ProgressBase: offset, ProgressTotal: total,
		Label: func(i, t int) string { return fmt.Sprintf("Books %d/%d (%s)", offset+i+1, t, r.summary()) },
	}, func(ctx context.Context, i int) error { return r.processBook(ctx, books[i]) })
}

func (r *explicitBackfillRun) runLibrary(ctx context.Context, cursor string) error {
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
		page, err := r.store.GetAllBooksFullFrom(cursor, explicitBackfillPageSize)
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
		if err := r.checkpoint(explicitBackfillCheckpoint{AfterBookID: cursor}); err != nil {
			r.log.Warn("checkpoint at %s failed: %s", logger.SanitizeLogValue(cursor), logger.SanitizeLogValue(err.Error()))
		}
		if r.limit > 0 && r.lookups.Load() >= r.limit {
			return nil
		}
	}
}

func (r *explicitBackfillRun) runBookIDs(ctx context.Context, ids []string) error {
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
func (r *explicitBackfillRun) processBook(ctx context.Context, b database.Book) error {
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
	case b.ExplicitSetBy == database.ExplicitSetByOwner:
		r.ownerSet.Add(1)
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
		if r.consecutive.Add(1) >= explicitBackfillMaxConsecutiveErrors {
			return fmt.Errorf("%s: %d books in a row failed their Audible lookup; stopping (last: %w)",
				explicitBackfillOpID, explicitBackfillMaxConsecutiveErrors, err)
		}
		return nil
	}
	r.consecutive.Store(0)
	// The product must be the one asked for: Audible can answer an old ASIN
	// with its replacement, whose flag need not be this book's.
	if id == nil || !strings.EqualFold(strings.TrimSpace(id.ASIN), asin) {
		r.notOnAudible.Add(1)
		return nil
	}
	if candidateManualOnly(*id) {
		r.manualOnly.Add(1)
		return nil
	}
	if id.Explicit == nil {
		r.noFlag.Add(1)
		return nil
	}
	r.apply(ctx, b, asin, *id.Explicit)
	return ctx.Err()
}

// apply gives b Audible's flag want, and a true one to the other copies in its
// version group. written reports that b now has it (or, in preview, would).
// audible-fill calls it too, for a book whose flag is not known.
func (r *explicitBackfillRun) apply(ctx context.Context, b database.Book, asin string, want bool) (written bool) {
	if b.Explicit != nil && *b.Explicit == want {
		r.alreadyCurrent.Add(1)
		if want {
			// A re-run repairs groups whose other copies were made after
			// this row was flagged.
			r.spreadToGroup(ctx, b)
		}
		return false
	}
	change := explicitBackfillChange{BookID: b.ID, Title: b.Title, ASIN: asin, Old: b.Explicit, New: want}
	if r.dry {
		r.counted(change)
		if want {
			r.spreadToGroup(ctx, markedExplicit(b))
		}
		return true
	}
	release, gone, err := holdBackfillBook(ctx, r.store.GetBookByID, b.ID)
	switch {
	case err != nil:
		if ctx.Err() == nil {
			r.bookError(b.ID, "lock book", err)
		}
		return false
	case gone:
		r.meanwhile.Add(1)
		return false
	}
	var row database.Book
	_, err = r.writer.Modify(b.ID, func(fresh *database.Book) error {
		if fresh.IsRetired() || fresh.ASIN == nil || !strings.EqualFold(strings.TrimSpace(*fresh.ASIN), asin) ||
			fresh.ExplicitSetBy == database.ExplicitSetByOwner {
			return errExplicitChangedMeanwhile
		}
		if fresh.Explicit != nil && *fresh.Explicit == want {
			return errExplicitAlreadyCurrent
		}
		v := want
		fresh.Explicit = &v
		row = *fresh
		return nil
	})
	// The book's own lock goes before any member's is taken, so two workers
	// on two copies of one work can never wait on each other.
	release()
	switch {
	case errors.Is(err, errExplicitAlreadyCurrent):
		r.alreadyCurrent.Add(1)
		if want {
			r.spreadToGroup(ctx, markedExplicit(b))
		}
	case errors.Is(err, errExplicitChangedMeanwhile):
		r.meanwhile.Add(1)
	case err != nil:
		r.bookError(b.ID, "write explicit flag", err)
	default:
		r.counted(change)
		if want {
			r.spreadToGroup(ctx, row)
		}
		return true
	}
	return false
}

// markedExplicit is b as it reads once Audible's true flag is on it.
func markedExplicit(b database.Book) database.Book {
	v := true
	b.Explicit = &v
	return b
}

// spreadToGroup gives src's Audible explicit mark to the other copies of the
// same work in its version group (database.ExplicitSpreadTargets says which).
// A reader sees the group's primary row, and organizing a book makes a new
// primary that may have no ASIN of its own, so without this the work stays
// visible through the copy Audible was never asked about.
func (r *explicitBackfillRun) spreadToGroup(ctx context.Context, src database.Book) {
	if src.VersionGroupID == nil || *src.VersionGroupID == "" || ctx.Err() != nil {
		return
	}
	members, err := r.store.GetBooksByVersionGroup(*src.VersionGroupID)
	if err != nil {
		r.bookError(src.ID, "read version group", err)
		return
	}
	byID := make(map[string]*database.Book, len(members))
	for i := range members {
		byID[members[i].ID] = &members[i]
	}
	asin := ""
	if src.ASIN != nil {
		asin = strings.TrimSpace(*src.ASIN)
	}
	for _, id := range database.ExplicitSpreadTargets(&src, members) {
		m := byID[id]
		change := explicitBackfillChange{BookID: id, Title: m.Title, ASIN: asin, Old: m.Explicit, New: true, SpreadFrom: src.ID}
		if r.dry {
			r.spread.Add(1)
			r.counted(change)
			continue
		}
		release, gone, err := holdBackfillBook(ctx, r.store.GetBookByID, id)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return
			}
			r.bookError(id, "lock group member", err)
			continue
		case gone:
			r.meanwhile.Add(1)
			continue
		}
		_, err = r.writer.Modify(id, func(fresh *database.Book) error {
			if !database.ExplicitSpreadApplies(&src, fresh) {
				return errExplicitChangedMeanwhile
			}
			v := true
			fresh.Explicit = &v
			return nil
		})
		release()
		switch {
		case errors.Is(err, errExplicitChangedMeanwhile):
			r.meanwhile.Add(1)
		case err != nil:
			r.bookError(id, "spread explicit flag", err)
		default:
			r.spread.Add(1)
			r.counted(change)
		}
	}
}

// counted tallies one write (or, in preview, would-be write).
func (r *explicitBackfillRun) counted(c explicitBackfillChange) {
	r.rewritten.Add(1)
	if c.Old == nil {
		r.filled.Add(1)
	}
	r.note(c)
}

func (r *explicitBackfillRun) bookError(bookID, what string, err error) {
	r.errored.Add(1)
	r.log.Warn("%s failed; book left alone: book_id=%s err=%s",
		what, logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(err.Error()))
}

// keepUpdatedAt writes through ModifyBookPreservingUpdatedAt when the writer
// itself offers it (a type assertion, never an unwrap past the run's own
// writer): the explicit flag is not in the audio tags, so the write must not
// make metadata.batch-save rewrite the book's files.
func keepUpdatedAt(w explicitBackfillWriter) repairs.BookModifier {
	if p, ok := w.(database.BookModifierPreservingUpdatedAt); ok {
		return preservingModifier{p}
	}
	return w
}

type preservingModifier struct {
	p database.BookModifierPreservingUpdatedAt
}

func (m preservingModifier) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	return m.p.ModifyBookPreservingUpdatedAt(id, fn)
}
