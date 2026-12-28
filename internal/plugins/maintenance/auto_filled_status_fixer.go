// file: internal/plugins/maintenance/auto_filled_status_fixer.go
// guid: 0644cc74-bfbb-4d95-bdc2-f59e9c65d1f6

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// autoFilledStatusFixerID is the Repairs-lane id of the auto-filled status
// fixer.
const autoFilledStatusFixerID = "maintenance.auto-filled-status"

// Skip kinds of an auto-filled status row.
const (
	afSkipGone       = "gone"
	afSkipRetired    = "retired"
	afSkipRuled      = "status_set"
	afSkipNoFetch    = "no_fetch_history"
	afSkipStatusLog  = "status_history"
	afSkipPossiblyGA = "possible_gated_apply"
)

// afClassPlainFetch is the class of an applicable row: a provider filled the
// book's fields and nothing in the book's history or candidate cache says the
// gated apply did it.
const afClassPlainFetch = "plain_fetch"

// afFillFields are the change-history fields a metadata fetch writes, by the
// names recordApplyHistory stores them under. The status backfill reads these
// to find a book a fetch filled; it does not read a book's other history.
var afFillFields = []string{
	"title", database.HistoryFieldAuthor, database.HistoryFieldSeries, "narrator", "description",
	"publisher", "language", "asin", "isbn10", "isbn13", "cover_url",
}

// afStatusField is the history field a review-status write is recorded under.
const afStatusField = "metadata_review_status"

// afHistoryLimit bounds the rows read per field. Newest first: only the
// latest fetch and the existence of an older one matter.
const afHistoryLimit = 20

// autoFilledStatusFixer marks the books a plain metadata fetch filled before
// 2026-11-29 as database.MetadataReviewAutoFilled. Until then a fetch (the
// search dialog's, organize's fetch-first, the iTunes import's) filled a book's
// empty fields and left no review status, so the book stayed "unmatched" for
// the batch fetch, the review lane and the panel counts, and was asked again
// on every scheduled run. From that date the fetch records the status itself
// (metafetch.recordAutoFill); this repairs the ones it did not.
//
// A row is a live book whose review status says nothing yet (none, empty or
// "pending") and whose change history has a "fetched" row for one of the
// fetch's fields. History alone cannot tell a plain fetch from the kept-title
// automatic apply, which also writes "fetched" rows under the provider's name
// and leaves the status alone (a gated apply that kept the book's title). The
// candidate cache is the second witness: a cached candidate from the provider
// the fields came from means the gated apply may have done it, and that row is
// HELD (possible_gated_apply), never applicable. A book whose history ever
// recorded a review-status change was ruled on and then reset by someone, and
// is held too (status_history): relabelling it would undo that reset.
//
// The plan is the dry run: it lists every row with the providers and fields
// behind it, and applies nothing. Apply writes one field, the status, through
// the Writer (a compare-and-set on the status the plan read), so "undo last
// apply" and the op revert both put the earlier status back. It touches no
// file and no candidate row.
type autoFilledStatusFixer struct{ p *Plugin }

func newAutoFilledStatusFixer(p *Plugin) *autoFilledStatusFixer {
	return &autoFilledStatusFixer{p: p}
}

var _ repairs.Fixer = (*autoFilledStatusFixer)(nil)

func (f *autoFilledStatusFixer) ID() string    { return autoFilledStatusFixerID }
func (f *autoFilledStatusFixer) Title() string { return "Fix the status of books a fetch filled" }
func (f *autoFilledStatusFixer) Description() string {
	return "Books a plain metadata fetch filled before it recorded a review status. They have provider-filled " +
		"fields in their history and no review status, so they are asked again on every scheduled fetch and " +
		"counted as unmatched. Apply sets their review status to auto_filled (filled by a fetch, the match not " +
		"verified); it changes nothing else and is undoable. A book whose cached candidates include one from the " +
		"provider that filled it may have been filled by a gated apply instead and is listed held, as is a book " +
		"whose review status was ever changed and reset. Run the trial first and read the count and a sample."
}

// Meta implements repairs.Fixer.
func (f *autoFilledStatusFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupMetadata,
		Rank:    4,
		Summary: "Marks books a plain fetch filled, so they stop being asked again.",
	}
}

// ITunesDatabaseOnly: the apply writes one database field of the book row and
// no file.
func (f *autoFilledStatusFixer) ITunesDatabaseOnly() bool { return true }

// afEvidence is what one book's decision reads.
type afEvidence struct {
	fields     []string  // fill fields with a fetched row
	sources    []string  // providers named on those rows
	latest     time.Time // newest fetched row
	fetchedN   int       // fetched rows read
	statusRows int       // review-status history rows (any change type)
	entry      *database.MetadataCandidateCache
}

// readEvidence reads the history and candidate cache of one book.
func (f *autoFilledStatusFixer) readEvidence(st FixerStores, id string) (afEvidence, error) {
	store, cache := st.OpsStore(), st.MetadataCacheStore()
	if store == nil || cache == nil {
		return afEvidence{}, fmt.Errorf("database not initialized")
	}
	var ev afEvidence
	srcSet := map[string]bool{}
	for _, field := range afFillFields {
		rows, err := store.GetMetadataChangeHistory(id, field, afHistoryLimit)
		if err != nil {
			return afEvidence{}, fmt.Errorf("read %s history of %s: %w", field, id, err)
		}
		seen := false
		for _, r := range rows {
			if r.ChangeType != "fetched" || strings.TrimSpace(r.Source) == "" {
				continue
			}
			ev.fetchedN++
			seen = true
			srcSet[afProvider(r.Source)] = true
			if r.ChangedAt.After(ev.latest) {
				ev.latest = r.ChangedAt
			}
		}
		if seen {
			ev.fields = append(ev.fields, field)
		}
	}
	for s := range srcSet {
		ev.sources = append(ev.sources, s)
	}
	sort.Strings(ev.sources)
	rows, err := store.GetMetadataChangeHistory(id, afStatusField, afHistoryLimit)
	if err != nil {
		return afEvidence{}, fmt.Errorf("read %s history of %s: %w", afStatusField, id, err)
	}
	ev.statusRows = len(rows)
	if ev.fetchedN > 0 {
		if ev.entry, err = cache.GetMetadataCache(id); err != nil {
			return afEvidence{}, fmt.Errorf("read the candidate cache of %s: %w", id, err)
		}
	}
	return ev, nil
}

// afProvider is the provider name behind a history source label. The apply
// path appends notes in parentheses ("Audible (owner-reviewed; ...)"); the
// provider is what comes before them.
func afProvider(source string) string {
	if i := strings.Index(source, " ("); i > 0 {
		source = source[:i]
	}
	return strings.TrimSpace(source)
}

// afCacheHoldsSource reports whether the cached row holds a candidate from one
// of the providers.
func afCacheHoldsSource(entry *database.MetadataCandidateCache, sources []string) bool {
	if entry == nil {
		return false
	}
	for _, raw := range entry.Candidates {
		var c struct {
			Source string `json:"source"`
		}
		if json.Unmarshal(raw, &c) == nil && slices.Contains(sources, c.Source) {
			return true
		}
	}
	return false
}

// Plan lists every live book a fetch filled whose review status says nothing.
// It is the dry run: nothing is written.
func (f *autoFilledStatusFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	store := st.OpsStore()
	if store == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	all, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("GetAllBooksCore: %w", err)
	}
	var cands []database.BookCore
	for i := range all {
		if all[i].IsRetired() || !database.MetadataRuledNothing(all[i].MetadataReviewStatus) {
			continue
		}
		cands = append(cands, all[i])
	}
	rows := make([]repairs.Row, len(cands))
	keep := make([]bool, len(cands))
	var done atomic.Int64
	// Each worker reads one book's history and writes only rows[i], keep[i].
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(cands)), func(_ context.Context, i int) error {
		defer done.Add(1)
		b := cands[i]
		ev, err := f.readEvidence(st, b.ID)
		if err != nil {
			r := repairs.Row{RowID: b.ID, BookIDs: []string{b.ID}, Title: b.Title, Skipped: "error",
				SkipReason: err.Error(), Reason: err.Error(), Risk: repairs.RiskReview}
			r.Fingerprint = afFingerprint(r, "error")
			rows[i], keep[i] = r, true
			return nil
		}
		r := afRow(b, ev)
		// A book no fetch filled is not a row: the plan lists the books the
		// backfill is about, not the whole library.
		if r.Skipped == afSkipNoFetch {
			return nil
		}
		rows[i], keep[i] = r, true
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: titleRepairWorkers(),
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Auto-filled status %d/%d", done.Load(), total) },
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

// Replan reads the book again. A book that was ruled on, retired or deleted
// since comes back skipped with a different fingerprint (changed_since_plan).
func (f *autoFilledStatusFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	store := st.OpsStore()
	if store == nil {
		return repairs.Row{}, fmt.Errorf("database not initialized")
	}
	b, err := store.GetBookByID(planned.RowID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read book %s: %w", planned.RowID, err)
	}
	held := func(kind, why string, title string) repairs.Row {
		r := repairs.Row{RowID: planned.RowID, BookIDs: []string{planned.RowID}, Title: title, Skipped: kind,
			SkipReason: why, Reason: why, Risk: repairs.RiskLow}
		r.Fingerprint = afFingerprint(r, kind)
		return r
	}
	if b == nil {
		return held(afSkipGone, "the book no longer exists", planned.Title), nil
	}
	if b.IsRetired() {
		return held(afSkipRetired, "the book was moved to the trash or merged into another book", b.Title), nil
	}
	ev, err := f.readEvidence(st, b.ID)
	if err != nil {
		return repairs.Row{}, err
	}
	return afRow(b.Core(), ev), nil
}

// afRow decides one row from what was read.
func afRow(b database.BookCore, ev afEvidence) repairs.Row {
	status := ""
	if b.MetadataReviewStatus != nil {
		status = *b.MetadataReviewStatus
	}
	r := repairs.Row{RowID: b.ID, BookIDs: []string{b.ID}, Title: b.Title, Risk: repairs.RiskLow, Class: afClassPlainFetch,
		Current: map[string]string{"status": status, "filled_fields": strings.Join(ev.fields, ","),
			"providers": strings.Join(ev.sources, ",")},
	}
	if !ev.latest.IsZero() {
		r.Current["last_fetch"] = ev.latest.UTC().Format("2006-01-02")
	}
	cacheSig := "none"
	if ev.entry != nil {
		cacheSig = fmt.Sprintf("%d|%s", len(ev.entry.Candidates), ev.entry.FetchedAt.UTC().Format(time.RFC3339Nano))
	}
	extra := strings.Join([]string{status, strconv.Itoa(ev.fetchedN), ev.latest.UTC().Format(time.RFC3339Nano),
		strconv.Itoa(ev.statusRows), cacheSig, strings.Join(ev.sources, ",")}, "\n")
	skip := func(kind, why string) repairs.Row {
		r.Skipped, r.SkipReason, r.Reason = kind, why, why
		r.Fingerprint = afFingerprint(r, extra)
		return r
	}
	switch {
	case !database.MetadataRuledNothing(b.MetadataReviewStatus):
		return skip(afSkipRuled, "the book's review status is already set")
	case ev.fetchedN == 0:
		return skip(afSkipNoFetch, "no metadata fetch filled this book")
	case ev.statusRows > 0:
		return skip(afSkipStatusLog, "the book's review status was changed and reset before; it is not relabelled")
	case afCacheHoldsSource(ev.entry, ev.sources):
		return skip(afSkipPossiblyGA, "the book's cached candidates include one from "+strings.Join(ev.sources, ", ")+
			", the provider that filled it: a gated apply that kept the title may have done it, which a plain fetch cannot be told from")
	}
	r.Proposed = map[string]string{"status": database.MetadataReviewAutoFilled}
	r.Reason = fmt.Sprintf("%s filled %s on %s and no review status was recorded", strings.Join(ev.sources, ", "),
		strings.Join(ev.fields, ", "), ev.latest.UTC().Format("2006-01-02"))
	r.Evidence = []string{
		fmt.Sprintf("%d fetched history rows across %d fields", ev.fetchedN, len(ev.fields)),
		"providers: " + strings.Join(ev.sources, ", "),
		"no review-status change was ever recorded for the book",
		"no cached candidate from those providers",
	}
	r.Detail = &afDecision{bookID: b.ID, from: status}
	r.Fingerprint = afFingerprint(r, extra)
	return r
}

// afDecision is what Apply writes for one row: the status it expects to find.
type afDecision struct {
	bookID string
	from   string
}

func afFingerprint(r repairs.Row, extra string) string {
	sum := sha256.Sum256([]byte(r.RowID + "\n" + r.Class + "\n" + r.Skipped + "\n" + extra))
	return hex.EncodeToString(sum[:])[:32]
}

// Writes implements repairs.Fixer: Journal (operations) beside Modify.
func (f *autoFilledStatusFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.Operations}
}

// Apply sets the book's review status to auto_filled, a compare-and-set on
// the status the plan read (the same rule as the fetch's own commit guard:
// only a status that says nothing yet is replaced). The metadata-history row
// Writer.Modify writes is what "undo last apply" restores; the op journal row
// below is what the op revert restores. An empty previous status is journaled
// as "", which both restore as no status.
func (f *autoFilledStatusFixer) Apply(_ context.Context, w *repairs.Writer, fresh repairs.Row) error {
	d, ok := fresh.Detail.(*afDecision)
	if !ok || d == nil {
		return fmt.Errorf("%s: row %s carries no decision", autoFilledStatusFixerID, fresh.RowID)
	}
	var prev string
	changed, err := w.ModifyLive(d.bookID, func(b *database.Book) error {
		cur := ""
		if b.MetadataReviewStatus != nil {
			cur = *b.MetadataReviewStatus
		}
		if !database.MetadataRuledNothing(b.MetadataReviewStatus) || cur != d.from {
			return fmt.Errorf("%w: book %s review status is now %q", repairs.ErrChangedSincePlan, d.bookID, cur)
		}
		prev = cur
		status := database.MetadataReviewAutoFilled
		b.MetadataReviewStatus = &status
		return nil
	})
	if err != nil {
		return err
	}
	if !slices.Contains(changed, afStatusField) {
		return fmt.Errorf("book %s: the write committed but recorded no review-status change", d.bookID)
	}
	if jerr := w.Journal(d.bookID, "metadata_update", afStatusField, prev, database.MetadataReviewAutoFilled); jerr != nil {
		return fmt.Errorf("%w: book %s marked auto_filled but not journaled: %w", repairs.ErrPartiallyApplied, d.bookID, jerr)
	}
	return nil
}
