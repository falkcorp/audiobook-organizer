// file: internal/plugins/maintenance/lost_candidates_fixer_test.go
// guid: cde35f5b-18f6-420d-bbdf-ba221050c4b8

package maintenance

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

const lcTestOpID = "op-lost-candidates-apply"

// lcDeps serves the lost-candidates fixer: canned latest outcomes, and a
// refetch that stores `found` candidates for the book (as the real batch
// fetch writes the cache) and records every call.
type lcDeps struct {
	fakeDeps
	st       *database.PebbleStore
	outcomes map[string]CandidateFetchOutcome
	found    map[string]int
	// skipped maps a book id to the detail the fetch declined it with (the
	// real fetch returns Status "skipped" for a retired or no-match book).
	skipped map[string]string
	// retiredSkip marks the skipped books the fetch declined because they are
	// retired (CandidateRefetchResult.Retired).
	retiredSkip map[string]bool

	mu        sync.Mutex
	refetched []string
	// heldDuring records, per refetched book, whether the book's lock
	// (internal/booklock) was held by someone when the refetch ran: a
	// TryHold of it failed.
	heldDuring map[string]bool
}

func (d *lcDeps) LatestCandidateFetchOutcomes() (map[string]CandidateFetchOutcome, error) {
	return d.outcomes, nil
}

func (d *lcDeps) LatestCandidateFetchOutcome(id string) (CandidateFetchOutcome, bool, error) {
	o, ok := d.outcomes[id]
	return o, ok, nil
}

func (d *lcDeps) RefetchMetadataCandidates(ctx context.Context, id string) (CandidateRefetchResult, error) {
	held := true
	if release, ok, err := booklock.TryHold(ctx, id); err == nil && ok {
		release()
		held = false
	}
	d.mu.Lock()
	d.refetched = append(d.refetched, id)
	if d.heldDuring == nil {
		d.heldDuring = map[string]bool{}
	}
	d.heldDuring[id] = held
	d.mu.Unlock()
	if detail, ok := d.skipped[id]; ok {
		return CandidateRefetchResult{Status: "skipped", Detail: "skipped: " + detail, Retired: d.retiredSkip[id]}, nil
	}
	n := d.found[id]
	cands := make([]json.RawMessage, 0, n)
	for range n {
		cands = append(cands, json.RawMessage(`{"title":"Found","author":"Someone","score":0.9}`))
	}
	if err := d.st.PutMetadataCache(&database.MetadataCandidateCache{BookID: id, FetchedAt: time.Now(), Candidates: cands}); err != nil {
		return CandidateRefetchResult{}, err
	}
	if n == 0 {
		return CandidateRefetchResult{Status: "no_match", Detail: "no candidates found"}, nil
	}
	return CandidateRefetchResult{Status: "matched", Candidates: n}, nil
}

type lcLib struct {
	t     *testing.T
	st    *database.PebbleStore
	deps  *lcDeps
	p     *Plugin
	fixer *lostCandidatesFixer
	ids   map[string]string
}

func newLCLib(t *testing.T) *lcLib {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	d := &lcDeps{store: st, st: st, outcomes: map[string]CandidateFetchOutcome{}, found: map[string]int{}}
	p := &Plugin{deps: d, standDownWait: noWait}
	return &lcLib{t: t, st: st, deps: d, p: p, fixer: newLostCandidatesFixer(p), ids: map[string]string{}}
}

var lcMatchedAt = time.Date(2026, 10, 2, 22, 43, 0, 0, time.UTC)

// book creates a book whose latest fetch outcome is status ("" for none).
func (l *lcLib) book(key, path, status string, edit func(*database.Book)) string {
	l.t.Helper()
	b := &database.Book{Title: "Book " + key, Format: "m4b", FilePath: path}
	if edit != nil {
		edit(b)
	}
	created, err := l.st.CreateBook(b)
	require.NoError(l.t, err)
	require.NoError(l.t, l.st.CreateBookFile(&database.BookFile{BookID: created.ID, FilePath: path + "/01.m4b", Format: "m4b"}))
	if status != "" {
		l.deps.outcomes[created.ID] = CandidateFetchOutcome{Status: status, At: lcMatchedAt}
	}
	l.ids[key] = created.ID
	return created.ID
}

func (l *lcLib) plan() (*repairs.PlanResult, map[string]repairs.Row) {
	l.t.Helper()
	series, err := l.st.GetAllSeries()
	require.NoError(l.t, err)
	res, err := repairs.RunPlan(context.Background(), l.fixer, nil, l.p.repairsPlanDeps(l.st, series), &fakeReporter{})
	require.NoError(l.t, err)
	stored := roundTripPlan(l.t, res)
	byKey := map[string]repairs.Row{}
	for key, id := range l.ids {
		for _, r := range stored.Rows {
			if r.RowID == id {
				byKey[key] = r
			}
		}
	}
	return &stored, byKey
}

func (l *lcLib) apply(plan *repairs.PlanResult, dry bool, keys ...string) *repairs.ApplyResult {
	l.t.Helper()
	series, err := l.st.GetAllSeries()
	require.NoError(l.t, err)
	var rowIDs []string
	for _, k := range keys {
		rowIDs = append(rowIDs, l.ids[k])
	}
	deps := repairs.ApplyDeps{Guard: l.st, Tags: repairsGuardTags(l.p.deps), Series: repairs.SeriesNamesFrom(series), OpID: lcTestOpID}
	if !dry {
		deps.Writer = repairs.NewWriter(l.st, l.st, l.fixer.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, lcTestOpID)
	}
	res, err := repairs.RunApply(context.Background(), l.fixer, plan, "op-lost-candidates-plan", rowIDs, dry, deps, &fakeReporter{})
	require.NoError(l.t, err)
	return res
}

func lcRowResult(res *repairs.ApplyResult, id string) repairs.RowResult {
	for _, r := range res.Rows {
		if r.RowID == id {
			return r
		}
	}
	return repairs.RowResult{}
}

func (l *lcLib) putCache(key string, n int, at time.Time) {
	l.t.Helper()
	cands := make([]json.RawMessage, 0, n)
	for range n {
		cands = append(cands, json.RawMessage(`{"title":"Kept","score":0.9}`))
	}
	require.NoError(l.t, l.st.PutMetadataCache(&database.MetadataCandidateCache{BookID: l.ids[key], FetchedAt: at, Candidates: cands}))
}

// The plan lists exactly the books that had a matched candidate and lost it;
// apply refetches only the selected ids, never applies metadata, and a dry
// run fetches nothing.
func TestLostCandidatesFixer_PlansAndAppliesByIDWithoutApplyingMetadata(t *testing.T) {
	l := newLCLib(t)
	asin := "B00LOSTAS1"
	matched, noMatch := "matched", "no_match"
	l.book("lost-asin", "/lib/A/Lost Asin", "matched", func(b *database.Book) { b.ASIN = &asin })
	l.book("lost-plain", "/lib/A/Lost Plain", "matched", nil)
	l.book("lost-empty", "/lib/A/Lost Empty", "matched", nil)
	l.book("lost-itunes", "/media/books/itunes/A/Lost iTunes", "matched", nil)
	l.book("has-cands", "/lib/A/Has Cands", "matched", nil)
	l.putCache("has-cands", 2, lcMatchedAt)
	l.book("applied", "/lib/A/Applied", "matched", func(b *database.Book) { b.MetadataReviewStatus = &matched })
	l.book("ruled-no-match", "/lib/A/Ruled", "matched", func(b *database.Book) { b.MetadataReviewStatus = &noMatch })
	l.book("never-matched", "/lib/A/Never", "no_match", nil)
	l.book("never-fetched", "/lib/A/Unfetched", "", nil)
	l.book("searched-since", "/lib/A/Searched Since", "matched", nil)
	l.putCache("searched-since", 0, lcMatchedAt.Add(time.Hour))
	l.deps.found[l.ids["lost-asin"]] = 3
	l.deps.found[l.ids["lost-plain"]] = 1

	plan, rows := l.plan()
	var keys []string
	for k := range rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	require.Equal(t, []string{"lost-asin", "lost-empty", "lost-itunes", "lost-plain", "searched-since"}, keys,
		"only books that lost a matched candidate are rows")
	require.True(t, rows["lost-asin"].Applicable())
	require.Equal(t, lostClassASIN, rows["lost-asin"].Class)
	require.Equal(t, lostClassNoASIN, rows["lost-plain"].Class)
	require.True(t, rows["lost-itunes"].Applicable(), "a fetch-only fixer is cleared for iTunes books")
	require.Equal(t, lostSkipSearchedSince, rows["searched-since"].Skipped)

	before := map[string]*database.Book{}
	for k, id := range l.ids {
		b, err := l.st.GetBookByID(id)
		require.NoError(t, err)
		before[k] = b
	}

	// Dry run: would_apply, and no provider is asked.
	dry := l.apply(plan, true, "lost-asin")
	require.Equal(t, repairs.OutcomeWouldApply, lcRowResult(dry, l.ids["lost-asin"]).Outcome)
	require.Empty(t, l.deps.refetched, "a dry run fetches nothing")

	res := l.apply(plan, false, "lost-asin", "lost-empty", "searched-since")
	require.Equal(t, repairs.OutcomeApplied, lcRowResult(res, l.ids["lost-asin"]).Outcome)
	empty := lcRowResult(res, l.ids["lost-empty"])
	require.Equal(t, repairs.OutcomeFailed, empty.Outcome)
	require.True(t, strings.Contains(empty.Error, errRefetchFoundNothing.Error()), empty.Error)
	require.Equal(t, repairs.OutcomeNotApplicable, lcRowResult(res, l.ids["searched-since"]).Outcome)
	sort.Strings(l.deps.refetched)
	want := []string{l.ids["lost-asin"], l.ids["lost-empty"]}
	sort.Strings(want)
	require.Equal(t, want, l.deps.refetched, "only the selected applicable ids are refetched")

	entry, err := l.st.GetMetadataCache(l.ids["lost-asin"])
	require.NoError(t, err)
	require.Len(t, entry.Candidates, 3)
	entry, err = l.st.GetMetadataCache(l.ids["lost-plain"])
	require.NoError(t, err)
	require.Nil(t, entry, "an unselected row is not refetched")

	// Nothing about any book changed: the fixer applies no metadata.
	for k, id := range l.ids {
		after, err := l.st.GetBookByID(id)
		require.NoError(t, err)
		require.Equal(t, before[k].Title, after.Title, k)
		require.Equal(t, before[k].ASIN, after.ASIN, k)
		require.Equal(t, before[k].MetadataReviewStatus, after.MetadataReviewStatus, k)
		require.Equal(t, before[k].AuthorID, after.AuthorID, k)
		hist, err := l.st.GetBookChangeHistory(id, 10)
		require.NoError(t, err)
		require.Empty(t, hist, "no metadata history for %s", k)
	}

	// A re-plan of a refetched book: it holds candidates, so it is no row.
	_, rows = l.plan()
	_, still := rows["lost-asin"]
	require.False(t, still)
	require.True(t, rows["lost-plain"].Applicable())
}

// A planned row whose book gained candidates (or was applied) before the
// apply is refused as changed_since_plan, not refetched.
func TestLostCandidatesFixer_ChangedSincePlanIsNotRefetched(t *testing.T) {
	l := newLCLib(t)
	l.book("lost", "/lib/B/Lost", "matched", nil)
	l.book("applied-later", "/lib/B/Applied Later", "matched", nil)
	plan, rows := l.plan()
	require.True(t, rows["lost"].Applicable())
	require.True(t, rows["applied-later"].Applicable())

	l.putCache("lost", 1, time.Now())
	matched := "matched"
	_, err := l.st.ModifyBook(l.ids["applied-later"], func(b *database.Book) error { b.MetadataReviewStatus = &matched; return nil })
	require.NoError(t, err)

	res := l.apply(plan, false, "lost", "applied-later")
	require.Equal(t, repairs.OutcomeChangedSincePlan, lcRowResult(res, l.ids["lost"]).Outcome)
	require.Equal(t, repairs.OutcomeChangedSincePlan, lcRowResult(res, l.ids["applied-later"]).Outcome)
	require.Empty(t, l.deps.refetched)
}

// The refetch writes the book's cache rows (metadata_cache and the ident: rows
// the write stages), which the kind declares per item: the book is held, by
// the repairs framework, for the whole refetch, so a scan batch or another job
// writing the book waits for it and nothing else does. A refetch that ran with
// the book free would write those rows unlocked.
func TestLostCandidatesFixer_RefetchRunsWithTheBookHeld(t *testing.T) {
	l := newLCLib(t)
	l.book("lost", "/lib/H/Lost", "matched", nil)
	l.deps.found[l.ids["lost"]] = 1
	plan, rows := l.plan()
	require.True(t, rows["lost"].Applicable())

	res := l.apply(plan, false, "lost")
	require.Equal(t, repairs.OutcomeApplied, lcRowResult(res, l.ids["lost"]).Outcome)
	require.Equal(t, map[string]bool{l.ids["lost"]: true}, l.deps.heldDuring,
		"the refetch ran while its book was not locked")
	// Released after the row: nothing is left held.
	release, ok, err := booklock.TryHold(context.Background(), l.ids["lost"])
	require.NoError(t, err)
	require.True(t, ok, "the book is still locked after the apply")
	release()
}

// What the refetch writes beyond its book's own rows: the shared provider
// answers, which the kind declares for its whole run.
func TestLostCandidatesFixer_DeclaresTheSharedProviderAnswers(t *testing.T) {
	p := &Plugin{deps: fakeDeps{}}
	f, ok := p.Repairs().Get(lostCandidatesFixerID)
	require.True(t, ok)
	sw, ok := f.(repairs.SharedWriter)
	require.True(t, ok, "the refetch fills the shared provider answers; the fixer must say so (repairs.SharedWriter)")
	require.Equal(t, []ops.Resource{ops.ResProviderAnswers}, sw.SharedWrites())
}

// The fixer is registered in the Repairs lane.
func TestLostCandidatesFixer_Registered(t *testing.T) {
	p := &Plugin{deps: fakeDeps{}}
	f, ok := p.Repairs().Get(lostCandidatesFixerID)
	require.True(t, ok)
	require.True(t, repairs.AllowsITunesDatabaseOnly(f))
	// It writes only the candidate cache, so its long refetch run does not
	// park the library scan (the engine takes no stand-down for it).
	require.True(t, repairs.SkipsScanStandDown(f))
}

// A retired book (merged into another book, as well as trashed) has no
// candidates worth refetching: a refetch spends provider quota on a row no
// apply accepts. The plan leaves it out, and a planned row whose book was
// retired since comes back skipped for the right reason ("retired", not "gone"
// and not a generic "refetch found no candidates (fetch status skipped)").
func TestLostCandidatesFixer_RetiredBooksAreNotPlannedAndReplanNamesWhy(t *testing.T) {
	l := newLCLib(t)
	l.book("merged", "/lib/R/Merged", "matched", func(b *database.Book) { b.MergedIntoBookID = new("someone-else") })
	l.book("live", "/lib/R/Live", "matched", nil)
	l.book("trashed-later", "/lib/R/Trashed Later", "matched", nil)
	l.book("merged-later", "/lib/R/Merged Later", "matched", nil)

	plan, rows := l.plan()
	_, mergedListed := rows["merged"]
	require.False(t, mergedListed, "a merged book is not a lost-candidates row")
	for _, k := range []string{"live", "trashed-later", "merged-later"} {
		require.True(t, rows[k].Applicable(), k)
	}

	trash := true
	_, err := l.st.ModifyBook(l.ids["trashed-later"], func(b *database.Book) error { b.MarkedForDeletion = &trash; return nil })
	require.NoError(t, err)
	_, err = l.st.ModifyBook(l.ids["merged-later"], func(b *database.Book) error { b.MergedIntoBookID = new("someone-else"); return nil })
	require.NoError(t, err)

	for _, k := range []string{"trashed-later", "merged-later"} {
		got, err := l.fixer.Replan(context.Background(), nil, rows[k], &fakeReporter{})
		require.NoError(t, err)
		require.Equal(t, "retired", got.Skipped, "%s: a retired book is skipped as retired", k)
		require.False(t, got.Applicable(), k)
		require.NotEqual(t, rows[k].Fingerprint, got.Fingerprint, "%s: the plan is stale", k)
	}

	// The live book's refetch must find something, or it is a legitimate
	// "found nothing" failure and the Applied assertion below is wrong.
	l.deps.found[l.ids["live"]] = 1
	res := l.apply(plan, false, "live", "trashed-later", "merged-later")
	require.Equal(t, repairs.OutcomeApplied, lcRowResult(res, l.ids["live"]).Outcome)
	require.Equal(t, repairs.OutcomeChangedSincePlan, lcRowResult(res, l.ids["trashed-later"]).Outcome)
	require.Equal(t, repairs.OutcomeChangedSincePlan, lcRowResult(res, l.ids["merged-later"]).Outcome)
	require.Equal(t, []string{l.ids["live"]}, l.deps.refetched, "a retired book is never refetched")
}

// A refetch the fetch declines to run at all for a reason other than
// retirement (the book was marked "no match" after the re-plan) searched
// nothing, so the row is a failure that says so: not a success, and not "found
// no candidates". (A retired skip is changed-since-plan: see
// TestLostCandidatesFixer_RefetchOfABookRetiredAfterTheReplanIsChangedSincePlan.)
func TestLostCandidatesFixer_RefetchTheFetchSkippedIsNotFoundNothing(t *testing.T) {
	l := newLCLib(t)
	l.book("declined", "/lib/R/Declined", "matched", nil)
	plan, rows := l.plan()
	require.True(t, rows["declined"].Applicable())

	l.deps.skipped = map[string]string{l.ids["declined"]: "marked no match"}
	res := l.apply(plan, false, "declined")
	got := lcRowResult(res, l.ids["declined"])
	require.Equal(t, repairs.OutcomeFailed, got.Outcome)
	require.Contains(t, got.Error, errRefetchSkipped.Error(), got.Error)
	require.Contains(t, got.Error, "marked no match", "the fetch's own reason is the detail")
	require.NotContains(t, got.Error, errRefetchFoundNothing.Error(), "nothing was searched, so nothing was found or not found")
}

// The race the engine's replan cannot close: the book is retired AFTER the
// replan and BEFORE the refetch, so the fetch declines it as retired. That is
// the same "changed since plan" the replan reports for a book retired earlier,
// not a failure; it matches the version-twin fixer's mapping of the same race.
func TestLostCandidatesFixer_RefetchOfABookRetiredAfterTheReplanIsChangedSincePlan(t *testing.T) {
	l := newLCLib(t)
	l.book("retired-late", "/lib/R/Retired Late", "matched", nil)
	plan, rows := l.plan()
	require.True(t, rows["retired-late"].Applicable())

	l.deps.skipped = map[string]string{l.ids["retired-late"]: "retired book"}
	l.deps.retiredSkip = map[string]bool{l.ids["retired-late"]: true}
	res := l.apply(plan, false, "retired-late")
	got := lcRowResult(res, l.ids["retired-late"])
	require.Equal(t, repairs.OutcomeChangedSincePlan, got.Outcome, got.Error)
	require.Contains(t, got.Error, "retired book", "the fetch's own reason is the detail")
	require.NotContains(t, got.Error, errRefetchFoundNothing.Error())
}

// A book a plain fetch filled (auto_filled) is already done for the repair, like
// an applied book: it is skipped as applied, in the row and in the scope test
// the planner and the changed-since-plan re-check share. A book with no status
// is a row.
func TestLostCandidatesRow_AutoFilledIsSkippedAsApplied(t *testing.T) {
	outcome := CandidateFetchOutcome{Status: "matched", At: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
	for _, c := range []struct {
		status  *string
		skipped string
	}{
		{new("matched"), lostSkipApplied},
		{new("audio_confirmed"), lostSkipApplied},
		{new(database.MetadataReviewAutoFilled), lostSkipApplied},
		{new("no_match"), lostSkipNoMatch},
		{nil, ""},
	} {
		b := database.BookCore{ID: "b", Title: "Batman: Hush", MetadataReviewStatus: c.status}
		r := lostCandidatesRow(lostCandidateInput{book: b, outcome: outcome, known: true})
		require.Equal(t, c.skipped, r.Skipped, "status %v", c.status)
		require.Equal(t, c.skipped != "", reviewRuled(&b), "reviewRuled for status %v", c.status)
	}
}
