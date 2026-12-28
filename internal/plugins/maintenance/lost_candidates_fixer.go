// file: internal/plugins/maintenance/lost_candidates_fixer.go
// guid: 0583655e-5bf4-4704-8046-c880bf7522b6

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// lostCandidatesFixerID is the Repairs-lane id of the lost-candidates fixer.
const lostCandidatesFixerID = "maintenance.refetch-lost-candidates"

// Skip kinds of a lost-candidates row.
const (
	lostSkipGone          = "gone"
	lostSkipApplied       = "applied"
	lostSkipNoMatch       = "marked_no_match"
	lostSkipHasCandidates = "has_candidates"
	lostSkipNotMatched    = "no_matched_fetch"
	lostSkipSearchedSince = "searched_since"
	// lostSkipRetired: the book was trashed or merged into another book. Not
	// "gone": the row still exists, and a refetch would spend provider quota
	// on a book no apply accepts.
	lostSkipRetired = "retired"
)

// Classes of a lost-candidates row: whether the book carries an ASIN now. The
// ASIN backfill filled one on most of these books (and that write dropped the
// candidates); the rest lost theirs to a title or author change.
const (
	lostClassASIN   = "asin_present"
	lostClassNoASIN = "no_asin"
)

// lostCandidatesFixer refetches the metadata candidates of books that had a
// matched candidate and lost it. Until 2026-10-05 the store deleted a book's
// cached candidates on ANY ASIN, ISBN or series change, and the apply paths
// deleted them after every apply; metafetch.asin-backfill fills empty ASINs
// every six hours, so books whose candidate it had just confirmed were left
// with an ASIN, no applied status and nothing to review (1,078 on production,
// plus 421 that lost theirs to the 10-04 author relink and junk-title
// retitles).
//
// A row is a live book (not trashed, not merged into another book) that is not
// applied and not marked "no match", whose latest metadata.candidate-fetch outcome is "matched" (the evidence it HAD a
// candidate: the deletion itself left no record), and whose candidate cache
// now holds none. A book whose cache row was searched again after that
// outcome and came back empty is skipped (searched_since): the providers
// already answered it as it is now.
//
// Apply runs the candidate-fetch op's own per-book fetch (unforced, through
// the server's shared provider gate; each provider's token bucket, Audible's
// 8/s included, still paces it) and writes the candidate cache only. It never
// applies metadata and never writes the book, so the iTunes path guard does
// not apply (ITunesDatabaseOnly); Doctor Who / Big Finish / Torchwood stay
// guarded. It takes no scan stand-down (NoScanStandDown). The engine runs
// rows on its bounded pool. A row whose refetch
// finds nothing reports failed with the fetch's message.
type lostCandidatesFixer struct{ p *Plugin }

func newLostCandidatesFixer(p *Plugin) *lostCandidatesFixer { return &lostCandidatesFixer{p: p} }

var _ repairs.Fixer = (*lostCandidatesFixer)(nil)

func (f *lostCandidatesFixer) ID() string    { return lostCandidatesFixerID }
func (f *lostCandidatesFixer) Title() string { return "Refetch lost metadata matches" }
func (f *lostCandidatesFixer) Description() string {
	return "Books a metadata search matched whose candidates were later deleted, and which are not applied. " +
		"Before 2026-10-05 an ASIN/ISBN fill (such as the six-hourly ASIN backfill) deleted them; a title or " +
		"author-name change still does, so books retitled or relinked by a repair land here too. Apply searches the " +
		"providers again for each selected book and stores the candidates for review. It never applies metadata " +
		"and never changes the book."
}

// Meta implements repairs.Fixer.
func (f *lostCandidatesFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupMetadata,
		Rank:    1,
		Summary: "Searches again for books whose metadata matches were deleted. Never changes the book.",
	}
}

// ITunesDatabaseOnly: the fixer writes no book row and no file, only the
// candidate cache (see the type comment).
func (f *lostCandidatesFixer) ITunesDatabaseOnly() bool { return true }

// NoScanStandDown: the fixer writes no library row the scan writes (only the
// book's candidate cache rows, written while the framework holds the row's
// book: see Apply), and a run is one provider round trip per row -- ten to
// twenty minutes for a full selection. Holding the library-scan stand-down for
// that whole time parked every scan for nothing, so the engine takes none for
// this fixer, and the Writer it is handed refuses every write
// (repairs.NoScanStandDown).
func (f *lostCandidatesFixer) NoScanStandDown() bool { return true }

var _ repairs.NoScanStandDown = (*lostCandidatesFixer)(nil)

// lostCandidateInput is everything one row's decision reads.
type lostCandidateInput struct {
	book    database.BookCore
	outcome CandidateFetchOutcome
	known   bool // outcome was found
	entry   *database.MetadataCandidateCache
}

// Plan lists every live, unapplied book whose latest fetch matched and whose
// candidate cache is empty now.
func (f *lostCandidatesFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	store, cache := st.OpsStore(), st.MetadataCacheStore()
	if store == nil || cache == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	outcomes, err := f.p.deps.LatestCandidateFetchOutcomes()
	if err != nil {
		return nil, fmt.Errorf("read the latest candidate-fetch outcomes: %w", err)
	}
	all, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("GetAllBooksCore: %w", err)
	}
	// The cheap filters run here; only a book whose latest fetch matched and
	// that nobody has ruled on reads its cache row.
	var cands []lostCandidateInput
	for i := range all {
		b := all[i]
		o, ok := outcomes[b.ID]
		if !ok || o.Status != "matched" || b.IsRetired() || reviewRuled(&b) {
			continue
		}
		cands = append(cands, lostCandidateInput{book: b, outcome: o, known: true})
	}
	rows := make([]repairs.Row, len(cands))
	keep := make([]bool, len(cands))
	var done atomic.Int64
	// Each worker writes only rows[i] and keep[i] for its own i.
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(cands)), func(_ context.Context, i int) error {
		defer done.Add(1)
		in := cands[i]
		entry, gerr := cache.GetMetadataCache(in.book.ID)
		if gerr != nil {
			r := repairs.Row{RowID: in.book.ID, BookIDs: []string{in.book.ID}, Title: in.book.Title,
				Skipped: "error", SkipReason: gerr.Error(), Reason: gerr.Error(), Risk: repairs.RiskReview}
			r.Fingerprint = lostFingerprint(r, "read-error")
			rows[i], keep[i] = r, true
			return nil
		}
		in.entry = entry
		r := lostCandidatesRow(in)
		// A book that still holds candidates is not a row: the plan lists
		// lost candidates only, not the whole matched backlog.
		if r.Skipped == lostSkipHasCandidates {
			return nil
		}
		rows[i], keep[i] = r, true
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: titleRepairWorkers(),
		ErrMode:     taskkit.ErrModeCollect,
		Label:       func(_, total int) string { return fmt.Sprintf("Lost candidates %d/%d", done.Load(), total) },
	})
	if runErr != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	out := make([]repairs.Row, 0, len(rows))
	for i := range rows {
		if keep[i] {
			out = append(out, rows[i])
		}
	}
	return out, nil
}

// Replan re-reads the book, its latest outcome and its cache row. A book that
// was applied, refetched or deleted since comes back skipped with a different
// fingerprint (changed_since_plan).
func (f *lostCandidatesFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	store, cache := st.OpsStore(), st.MetadataCacheStore()
	if store == nil || cache == nil {
		return repairs.Row{}, fmt.Errorf("database not initialized")
	}
	b, err := store.GetBookByID(planned.RowID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read book %s: %w", planned.RowID, err)
	}
	if b == nil {
		r := repairs.Row{RowID: planned.RowID, BookIDs: []string{planned.RowID}, Skipped: lostSkipGone,
			SkipReason: "the book no longer exists", Risk: repairs.RiskLow}
		r.Reason = r.SkipReason
		r.Fingerprint = lostFingerprint(r, "gone")
		return r, nil
	}
	if b.IsRetired() {
		r := repairs.Row{RowID: planned.RowID, BookIDs: []string{planned.RowID}, Title: b.Title, Skipped: lostSkipRetired,
			SkipReason: "the book was moved to the trash or merged into another book", Risk: repairs.RiskLow}
		r.Reason = r.SkipReason
		r.Fingerprint = lostFingerprint(r, "retired")
		return r, nil
	}
	o, ok, err := f.p.deps.LatestCandidateFetchOutcome(b.ID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read the latest candidate-fetch outcome of %s: %w", b.ID, err)
	}
	entry, err := cache.GetMetadataCache(b.ID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read the candidate cache of %s: %w", b.ID, err)
	}
	return lostCandidatesRow(lostCandidateInput{book: b.Core(), outcome: o, known: ok, entry: entry}), nil
}

// reviewRuled reports whether the book carries a review verdict that takes it
// out of scope: applied (audiobooks.BookMetadataApplied) or marked no match.
func reviewRuled(b *database.BookCore) bool {
	if b.MetadataReviewStatus == nil {
		return false
	}
	book := b.ToBook()
	return audiobooks.BookMetadataApplied(&book) || *b.MetadataReviewStatus == "no_match"
}

// lostCandidatesRow decides one row from what in read.
func lostCandidatesRow(in lostCandidateInput) repairs.Row {
	b := in.book
	asin := ""
	if b.ASIN != nil {
		asin = strings.TrimSpace(*b.ASIN)
	}
	status := ""
	if b.MetadataReviewStatus != nil {
		status = *b.MetadataReviewStatus
	}
	r := repairs.Row{RowID: b.ID, BookIDs: []string{b.ID}, Title: b.Title, Risk: repairs.RiskLow,
		Class: lostClassNoASIN, Current: map[string]string{"candidates": "0"}}
	if asin != "" {
		r.Class = lostClassASIN
		r.Current["asin"] = asin
	}
	if in.known {
		r.Current["last_fetch"] = in.outcome.Status + " " + in.outcome.At.UTC().Format("2006-01-02")
	}
	cacheState := "none"
	count := 0
	if in.entry != nil {
		count = len(in.entry.Candidates)
		r.Current["candidates"] = strconv.Itoa(count)
		cacheState = fmt.Sprintf("%d|%s|%s", count, in.entry.FetchedAt.UTC().Format(time.RFC3339Nano), lastEmpty(in.entry))
	}
	extra := strings.Join([]string{asin, status, in.outcome.Status, in.outcome.At.UTC().Format(time.RFC3339Nano), cacheState}, "\n")
	skip := func(kind, why string) repairs.Row {
		r.Skipped, r.SkipReason, r.Reason = kind, why, why
		r.Fingerprint = lostFingerprint(r, extra)
		return r
	}
	switch {
	case database.MetadataAppliedOrFilled(b.MetadataReviewStatus):
		return skip(lostSkipApplied, "the book's metadata has been applied")
	case status == "no_match":
		return skip(lostSkipNoMatch, "the book is marked \"no match\"")
	case count > 0:
		return skip(lostSkipHasCandidates, "the book has cached candidates")
	case !in.known || in.outcome.Status != "matched":
		return skip(lostSkipNotMatched, "the book's latest metadata search did not match")
	case in.entry != nil && searchedAfter(in.entry, in.outcome.At) && in.entry.FallbackDeferred():
		// Not "returned nothing": the chain found nothing, and a fallback
		// provider (Google Books) was not asked yet -- its daily budget was
		// spent or it was held -- so the scheduled fetch asks it later.
		return skip(lostSkipSearchedSince, "the book was searched again after the match; the chain found nothing and a fallback "+
			"lookup was deferred to a later run (budget spent or provider held)")
	case in.entry != nil && searchedAfter(in.entry, in.outcome.At):
		return skip(lostSkipSearchedSince, "the book was searched again after the match and the providers returned nothing")
	}
	r.Proposed = map[string]string{"candidates": "refetch"}
	r.Reason = "a metadata search matched this book on " + in.outcome.At.UTC().Format("2006-01-02") +
		", but its candidates are gone; a later change to the book deleted them"
	r.Evidence = []string{"latest candidate fetch: matched", "cached candidates now: " + strconv.Itoa(count)}
	r.Fingerprint = lostFingerprint(r, extra)
	return r
}

// lastEmpty formats entry.LastEmptyFetchAt for the fingerprint.
func lastEmpty(e *database.MetadataCandidateCache) string {
	if e.LastEmptyFetchAt == nil {
		return ""
	}
	return e.LastEmptyFetchAt.UTC().Format(time.RFC3339Nano)
}

// searchedAfter reports whether the cache row records a search after t.
func searchedAfter(e *database.MetadataCandidateCache, t time.Time) bool {
	if e.FetchedAt.After(t) {
		return true
	}
	return e.LastEmptyFetchAt != nil && e.LastEmptyFetchAt.After(t)
}

func lostFingerprint(r repairs.Row, extra string) string {
	sum := sha256.Sum256([]byte(r.RowID + "\n" + r.Title + "\n" + r.Skipped + "\n" + extra))
	return hex.EncodeToString(sum[:])[:32]
}

// errRefetchFoundNothing marks a refetch that left the book with no
// candidates.
var errRefetchFoundNothing = errors.New("refetch found no candidates")

// errRefetchSkipped marks a refetch the fetch declined to run at all: the book
// was retired (trashed or merged) or marked "no match" after the re-plan. A
// retired skip is also repairs.ErrChangedSincePlan (see Apply).
var errRefetchSkipped = errors.New("refetch skipped")

// errRefetchDeferred marks a refetch whose fallback lookup was put off to a
// later run: the chain found nothing and Google Books was not asked yet.
var errRefetchDeferred = errors.New("refetch deferred: the chain found nothing and a fallback lookup was put off to a later run")

// Writes implements repairs.Fixer: nothing through the Writer (NoScanStandDown: it refuses every write).
// The refetch is the candidate-fetch op's per-book fetch, which fills the
// shared provider answers (pcache:q:, pcache:asin:) as well as the book's own
// cache rows. Two books asking the same question share those rows, so no
// book's lock covers them and the kind writes provider_answers for its whole
// run, as metadata.candidate-fetch does. The book's own rows
// (metadata_cache:<id>, metadata_fetch_cache:<id>:, pcache:book:<id> and the
// ident: rows the cache write stages) are the per-item metadata_cache and
// indexes every fixer declares.
func (f *lostCandidatesFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.ProviderAnswers}
}

// Apply refetches the book's candidates. It writes nothing through w: the
// candidate cache is not book data, and nothing is applied.
//
// The refetch writes the book's cache rows (metadata_cache and the ident: rows
// the write stages), which the kind declares per item: the framework holds the
// row's books (internal/booklock, through the repairs engine's lockedReplan)
// from the re-plan until Apply returns, so the whole fetch -- the read of the
// book, the provider asks and the cache write -- runs under the book's lock,
// as the candidate-fetch op's per-book step does. That hold is checked here
// before the fetch (repairs.CheckBooks), so a framework change that stopped
// holding the book fails the row instead of writing the cache unlocked.
func (f *lostCandidatesFixer) Apply(ctx context.Context, w *repairs.Writer, fresh repairs.Row) error {
	if w != nil {
		if err := repairs.CheckBooks(w, fresh.RowID); err != nil {
			return err
		}
	}
	res, err := f.p.deps.RefetchMetadataCandidates(ctx, fresh.RowID)
	if err != nil {
		return fmt.Errorf("refetch candidates of %s: %w", fresh.RowID, err)
	}
	if res.Candidates == 0 {
		if res.Status == "skipped" {
			// The fetch declined the book (retired since the re-plan, or marked
			// "no match"), so nothing was searched: not "found nothing". The
			// fetch's own reason is the detail.
			detail := strings.TrimPrefix(res.Detail, "skipped: ")
			if res.Retired {
				// Retired between the replan and this refetch: the same "changed
				// since plan" the replan reports for a book retired earlier (the
				// version-twin fixer maps the same race the same way), not a failure.
				return fmt.Errorf("%w: %w: %s", repairs.ErrChangedSincePlan, errRefetchSkipped, detail)
			}
			return fmt.Errorf("%w: %s", errRefetchSkipped, detail)
		}
		if res.Status == "deferred" {
			// A deferral is not "found nothing": a fallback provider was not
			// asked yet (budget spent, a throttle hold, a passing failure).
			return fmt.Errorf("%w: %s", errRefetchDeferred, res.Detail)
		}
		return fmt.Errorf("%w (fetch status %s): %s", errRefetchFoundNothing, res.Status, res.Detail)
	}
	return nil
}
