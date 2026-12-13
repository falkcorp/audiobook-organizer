// file: internal/server/candidate_fallback_test.go
// guid: e354c0f7-eb13-49b7-94fa-e4fe6d9b985a

package server

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	cphttp "github.com/falkcorp/mediacore/integrations/providerhttp"
)

// callLog records the order providers are first asked in.
type callLog struct {
	mu  sync.Mutex
	seq []string
}

func (l *callLog) add(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !slices.Contains(l.seq, name) {
		l.seq = append(l.seq, name)
	}
}

func (l *callLog) order() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.seq)
}

// idSource is a fake provider that declares a provider id, so the fallback
// plan recognises it. No network: every answer is canned. A Google Books
// fake reserves from the fixture's quota per request, as the instance's gate
// does (core providerhttp Limits.Daily), and counts only the requests the
// quota let through.
type idSource struct {
	id, name string
	log      *callLog
	calls    atomic.Int64
	mu       sync.Mutex
	// answer returns the results for a title query; nil = nothing.
	answer func(title string) []metadata.BookMetadata
	err    error
	// quota, when set, is reserved from per request (Google Books).
	quota *testQuota
}

func (f *idSource) ProviderID() string { return f.id }
func (f *idSource) Name() string       { return f.name }
func (f *idSource) search(ctx context.Context, title string) ([]metadata.BookMetadata, error) {
	if f.quota != nil {
		if err := f.quota.reserve(ctx); err != nil {
			return nil, err
		}
	}
	f.calls.Add(1)
	if f.log != nil {
		f.log.add(f.name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if f.answer == nil {
		return nil, nil
	}
	return f.answer(title), nil
}
func (f *idSource) SearchByTitle(ctx context.Context, title string) ([]metadata.BookMetadata, error) {
	return f.search(ctx, title)
}
func (f *idSource) SearchByTitleAndAuthor(ctx context.Context, title, _ string) ([]metadata.BookMetadata, error) {
	return f.search(ctx, title)
}

// answersTitle answers any query with one audiobook record for the given
// title: an exact title with a narrator, which scores above the apply floor
// (applygate.MinScore) for a book of that title.
func answersTitle(title, author string) func(string) []metadata.BookMetadata {
	return func(string) []metadata.BookMetadata {
		return []metadata.BookMetadata{{Title: title, Author: author, Narrator: "N. Reader", CoverURL: "https://example.invalid/c.jpg"}}
	}
}

// answersRecord answers any query with rec.
func answersRecord(rec metadata.BookMetadata) func(string) []metadata.BookMetadata {
	return func(string) []metadata.BookMetadata { return []metadata.BookMetadata{rec} }
}

type fallbackFixture struct {
	s         *Server
	store     database.Store
	mfs       *metafetch.Service
	log       *callLog
	audible   *idSource
	openlib   *idSource
	google    *idSource
	budget    *testQuota
	holds     map[string]metadata.ProviderHold
	clock     time.Time
	limit     int
	opCounter int
}

// newFallbackFixture builds a server with Audible, Open Library and Google
// Books fakes (in that chain order) and installs a process Google Books
// quota whose BACKGROUND share is limit lookups per day (total limit+200),
// read through metadata.Installed (fixtureProviders) as the gate's is. Not
// parallel: the installed Providers are process-wide.
func newFallbackFixture(t *testing.T, limit int) *fallbackFixture {
	t.Helper()
	s, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	f := &fallbackFixture{s: s, store: s.storeForWiring(), log: &callLog{}, limit: limit,
		clock: time.Date(2026, 10, 6, 18, 0, 0, 0, time.UTC)}
	f.audible = &idSource{id: metadata.SourceIDAudible, name: "Audible", log: f.log}
	f.openlib = &idSource{id: metadata.SourceIDOpenLibrary, name: "Open Library", log: f.log}
	f.google = &idSource{id: metadata.SourceIDGoogleBooks, name: "Google Books", log: f.log}
	f.mfs = metafetch.NewService(f.store)
	f.mfs.SetOverrideSources([]metadata.MetadataSource{f.audible, f.openlib, f.google})
	s.metadataFetchService = f.mfs
	f.budget = &testQuota{f: f}
	f.google.quota = f.budget
	f.holds = map[string]metadata.ProviderHold{}
	t.Cleanup(metadata.InstallProviders(fixtureProviders{Providers: metadata.Installed(), f: f}))
	return f
}

// quotaTier is the tier a quota count is read at.
type quotaTier bool

const (
	tierBackground  quotaTier = false
	tierInteractive quotaTier = true
)

// testQuota is one instance's daily quota as the gate keeps it: one counter,
// background requests stopping at their share, interactive ones (the
// context's providerhttp.WithInteractive) at the total.
// The background share is the fixture's limit as it stands (a test raises it
// mid-run), the total 200 more; the count starts over on a new quota day of the
// fixture's clock.
type testQuota struct {
	mu   sync.Mutex
	used int
	day  string
	f    *fallbackFixture
}

func (q *testQuota) limit(t quotaTier) int {
	if t == tierInteractive {
		return q.f.limit + 200
	}
	return q.f.limit
}

// roll starts the count over on a new quota day (midnight Pacific, as HEAD's
// and core's daily quotas both keep it). Called with mu held.
func (q *testQuota) roll() {
	pacific, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		pacific = time.UTC
	}
	if d := q.f.clock.In(pacific).Format(time.DateOnly); d != q.day {
		q.day, q.used = d, 0
	}
}

func (q *testQuota) reserve(ctx context.Context) error {
	interactive, _, _ := cphttp.GateFlags(ctx)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.roll()
	if q.used >= q.limit(quotaTier(interactive)) {
		return &cphttp.Refusal{Reason: cphttp.ReasonQuota, Err: cphttp.ErrQuotaSpent}
	}
	q.used++
	return nil
}

// Used is the day's count.
func (q *testQuota) Used() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.roll()
	return q.used
}

// Remaining is what the tier has left today.
func (q *testQuota) Remaining(t quotaTier) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.roll()
	return max(q.limit(t)-q.used, 0)
}

// fixtureProviders is metadata.Providers reading the fixture's Google Books
// quota and holds.
type fixtureProviders struct {
	metadata.Providers
	f *fallbackFixture
}

func (p fixtureProviders) Hold(id string) (metadata.ProviderHold, bool) {
	h, ok := p.f.holds[id]
	return h, ok
}

func (p fixtureProviders) QuotaRemaining(_ context.Context, id string, interactive bool) (int, bool, error) {
	if id != metadata.SourceIDGoogleBooks {
		return 0, false, nil
	}
	return p.f.budget.Remaining(quotaTier(interactive)), true, nil
}

func (f *fallbackFixture) book(t *testing.T, title string, mutate ...func(*database.Book)) *database.Book {
	t.Helper()
	b := &database.Book{Title: title, FilePath: "/lib/" + title + "/book.m4b"}
	for _, m := range mutate {
		m(b)
	}
	created, err := f.store.CreateBook(b)
	if err != nil {
		t.Fatalf("CreateBook %q: %v", title, err)
	}
	return created
}

func (f *fallbackFixture) run(t *testing.T, ids ...string) map[string]CandidateResult {
	t.Helper()
	f.opCounter++
	return runCandidateFetch(t, f.s, fmt.Sprintf("op-fallback-%d", f.opCounter), ids, false)
}

func (f *fallbackFixture) resetCalls() {
	for _, src := range []*idSource{f.audible, f.openlib, f.google} {
		src.calls.Store(0)
	}
	f.log = &callLog{}
	f.audible.log, f.openlib.log, f.google.log = f.log, f.log, f.log
}

func stepOutcomes(steps []metabatch.FallbackStep) []string {
	out := make([]string, 0, len(steps))
	for _, st := range steps {
		out = append(out, st.Provider+"="+st.Outcome)
	}
	return out
}

// Audible finds nothing, Open Library finds nothing, Google Books finds the
// book: the providers are asked in that order and the Google candidate lands
// as an ordinary fetched candidate with its source recorded.
func TestCandidateFallback_AsksOpenLibraryThenGoogleAfterAudibleMiss(t *testing.T) {
	f := newFallbackFixture(t, 800)
	f.google.answer = answersTitle("Obscure Field Guide", "A. Writer")
	b := f.book(t, "Obscure Field Guide")

	r := f.run(t, b.ID)[b.ID]
	if r.Status != "matched" || r.Candidate == nil || r.Candidate.Source != "Google Books" {
		t.Fatalf("result = {status %q, candidate %+v}, want matched from Google Books", r.Status, r.Candidate)
	}
	if got, want := f.log.order(), []string{"Audible", "Open Library", "Google Books"}; !slices.Equal(got, want) {
		t.Fatalf("provider order = %v, want %v", got, want)
	}
	if got, want := stepOutcomes(r.Fallback), []string{"openlibrary=no_match", "google-books=matched"}; !slices.Equal(got, want) {
		t.Fatalf("fallback steps = %v, want %v", got, want)
	}
	if got := f.google.calls.Load(); got != 1 {
		t.Fatalf("Google Books calls = %d, want 1", got)
	}
	if got := f.budget.Remaining(tierBackground); got != 799 {
		t.Fatalf("budget remaining = %d, want 799", got)
	}
	entry, err := f.store.GetMetadataCache(b.ID)
	if err != nil || entry == nil || len(entry.Candidates) == 0 {
		t.Fatalf("cache row = %+v (err %v), want the Google candidate cached for review", entry, err)
	}
}

// An Audible match means neither fallback provider is asked.
func TestCandidateFallback_NoFallbackWhenAudibleMatched(t *testing.T) {
	f := newFallbackFixture(t, 800)
	f.audible.answer = answersTitle("The Hobbit", "J.R.R. Tolkien")
	f.openlib.answer = answersTitle("The Hobbit", "J.R.R. Tolkien")
	f.google.answer = answersTitle("The Hobbit", "J.R.R. Tolkien")
	b := f.book(t, "The Hobbit")

	r := f.run(t, b.ID)[b.ID]
	if r.Status != "matched" || r.Candidate == nil || r.Candidate.Source != "Audible" {
		t.Fatalf("result = {status %q, candidate %+v}, want matched from Audible", r.Status, r.Candidate)
	}
	if ol, gb := f.openlib.calls.Load(), f.google.calls.Load(); ol != 0 || gb != 0 {
		t.Fatalf("fallback calls: Open Library %d, Google Books %d; want 0 and 0 after an Audible match", ol, gb)
	}
	if len(r.Fallback) != 0 {
		t.Fatalf("fallback steps = %v, want none", stepOutcomes(r.Fallback))
	}
	if got := f.budget.Remaining(tierBackground); got != 800 {
		t.Fatalf("budget remaining = %d, want 800 (untouched)", got)
	}
}

// An Open Library match stops the chain before Google Books.
func TestCandidateFallback_OpenLibraryMatchSkipsGoogle(t *testing.T) {
	f := newFallbackFixture(t, 800)
	f.openlib.answer = answersTitle("Small Press Novel", "B. Author")
	f.google.answer = answersTitle("Small Press Novel", "B. Author")
	b := f.book(t, "Small Press Novel")

	r := f.run(t, b.ID)[b.ID]
	if r.Status != "matched" || r.Candidate == nil || r.Candidate.Source != "Open Library" {
		t.Fatalf("result = {status %q, candidate %+v}, want matched from Open Library", r.Status, r.Candidate)
	}
	if got := f.google.calls.Load(); got != 0 {
		t.Fatalf("Google Books calls = %d, want 0", got)
	}
	if got, want := stepOutcomes(r.Fallback), []string{"openlibrary=matched"}; !slices.Equal(got, want) {
		t.Fatalf("fallback steps = %v, want %v", got, want)
	}
}

// A spent daily budget DEFERS the book: it is not a no_match, its cache row
// records no Google answer, and on the next quota day only Google is asked --
// Audible and Open Library already said no for the same search identity.
func TestCandidateFallback_BudgetExhaustionDefersAndNextDayAsksOnlyGoogle(t *testing.T) {
	f := newFallbackFixture(t, 1)
	a := f.book(t, "Uncatalogued Memoir One")
	b := f.book(t, "Uncatalogued Memoir Two")

	res := f.run(t, a.ID, b.ID)
	if got := f.google.calls.Load(); got != 1 {
		t.Fatalf("Google Books calls = %d, want exactly 1 (budget 1)", got)
	}
	var deferredID, askedID string
	for id, r := range res {
		switch r.Status {
		case candidateStatusDeferred:
			deferredID = id
		case "no_match":
			askedID = id
		default:
			t.Fatalf("book %s status = %q (%s), want one deferred and one no_match", id, r.Status, r.Error)
		}
	}
	if deferredID == "" || askedID == "" {
		t.Fatalf("results = %+v, want one deferred and one no_match", res)
	}
	if got, want := stepOutcomes(res[deferredID].Fallback), []string{"openlibrary=no_match", "google-books=deferred"}; !slices.Equal(got, want) {
		t.Fatalf("deferred book's steps = %v, want %v", got, want)
	}
	entry, err := f.store.GetMetadataCache(deferredID)
	if err != nil || entry == nil {
		t.Fatalf("deferred book's cache row: %v %v", entry, err)
	}
	if _, ok := entry.EmptyAnswers["Google Books"]; ok {
		t.Fatal("deferred book's cache row records a Google Books answer; Google was never asked")
	}
	for _, name := range []string{"Audible", "Open Library"} {
		if _, ok := entry.EmptyAnswers[name]; !ok {
			t.Fatalf("deferred book's cache row lacks %s's empty answer (tried-provider memory): %v", name, entry.EmptyAnswers)
		}
	}

	// Same day: still deferred, and nobody is asked again.
	f.resetCalls()
	again := f.run(t, deferredID)[deferredID]
	if again.Status != candidateStatusDeferred {
		t.Fatalf("same-day rerun status = %q, want deferred", again.Status)
	}
	if n := f.audible.calls.Load() + f.openlib.calls.Load() + f.google.calls.Load(); n != 0 {
		t.Fatalf("same-day rerun made %d provider calls, want 0", n)
	}

	// Next quota day: only Google is asked.
	f.clock = f.clock.Add(24 * time.Hour)
	f.resetCalls()
	next := f.run(t, deferredID, askedID)
	if got := f.google.calls.Load(); got != 1 {
		t.Fatalf("next-day Google Books calls = %d, want 1", got)
	}
	if n := f.audible.calls.Load() + f.openlib.calls.Load(); n != 0 {
		t.Fatalf("next day re-asked Audible/Open Library %d times; they already answered this identity", n)
	}
	if r := next[deferredID]; r.Status != "no_match" {
		t.Fatalf("next-day status = %q, want no_match", r.Status)
	}
	if r := next[askedID]; r.Status != "no_match" || r.Cached != candidateCachedKnownEmpty {
		t.Fatalf("fully-answered book = {%q, cached %q}, want known-empty no_match", r.Status, r.Cached)
	}
}

// A throttle hold on Google Books defers without spending budget or calling.
func TestCandidateFallback_GoogleThrottleHoldDefers(t *testing.T) {
	f := newFallbackFixture(t, 800)
	f.holds[metadata.SourceIDGoogleBooks] = metadata.ProviderHold{
		ProviderID: metadata.SourceIDGoogleBooks, Reason: "daily-quota",
		Until: time.Now().Add(time.Hour), SetAt: time.Now(),
	}
	b := f.book(t, "Held Title")

	r := f.run(t, b.ID)[b.ID]
	if r.Status != candidateStatusDeferred {
		t.Fatalf("status = %q (%s), want deferred", r.Status, r.Error)
	}
	if got := f.google.calls.Load(); got != 0 {
		t.Fatalf("Google Books calls = %d, want 0 while held", got)
	}
	if got := f.budget.Remaining(tierBackground); got != 800 {
		t.Fatalf("budget remaining = %d, want 800 (no reservation while held)", got)
	}
}

// A passing Google Books failure (a 5xx) defers too (it is not an answer),
// and the reservation is not refunded.
func TestCandidateFallback_GoogleFailureDefers(t *testing.T) {
	f := newFallbackFixture(t, 800)
	f.google.err = &metadata.ProviderStatusError{Provider: metadata.SourceIDGoogleBooks, Status: 503, Body: "backend error"}
	b := f.book(t, "Flaky Title")

	r := f.run(t, b.ID)[b.ID]
	if r.Status != candidateStatusDeferred {
		t.Fatalf("status = %q (%s), want deferred", r.Status, r.Error)
	}
	if got := f.budget.Remaining(tierBackground); got != 799 {
		t.Fatalf("budget remaining = %d, want 799 (a failed lookup still counts)", got)
	}
}

// The fetch-side gates (S6): a book whose metadata is applied asks no
// fallback provider; an owner-manual-only (Doctor Who / Big Finish) book
// still asks Open Library (free; its candidates go to the review list for a
// manual apply) but never spends Google quota; a book the owner marked "no
// match" is skipped before any search.
func TestCandidateFallback_Exclusions(t *testing.T) {
	f := newFallbackFixture(t, 800)
	f.google.answer = answersTitle("anything", "x")
	applied, noMatch := "matched", "no_match"
	appliedBook := f.book(t, "Already Applied Book", func(b *database.Book) { b.MetadataReviewStatus = &applied })
	dw := f.book(t, "Doctor Who - The Chimes of Midnight")
	rejected := f.book(t, "Owner Rejected Book", func(b *database.Book) { b.MetadataReviewStatus = &noMatch })

	res := f.run(t, appliedBook.ID, dw.ID, rejected.ID)
	if ol, gb := f.openlib.calls.Load(), f.google.calls.Load(); ol != 1 || gb != 0 {
		t.Fatalf("fallback calls: Open Library %d, Google Books %d; want 1 (the Doctor Who book) and 0", ol, gb)
	}
	if got, want := stepOutcomes(res[appliedBook.ID].Fallback), []string{"openlibrary=skipped", "google-books=skipped"}; !slices.Equal(got, want) {
		t.Fatalf("applied book steps = %v, want %v", got, want)
	}
	if got, want := stepOutcomes(res[dw.ID].Fallback), []string{"openlibrary=no_match", "google-books=skipped"}; !slices.Equal(got, want) {
		t.Fatalf("owner-manual-only book steps = %v, want %v", got, want)
	}
	if r := res[rejected.ID]; r.Status != "skipped" {
		t.Fatalf("owner-rejected book status = %q, want skipped", r.Status)
	}
	if got := f.budget.Remaining(tierBackground); got != 800 {
		t.Fatalf("budget remaining = %d, want 800", got)
	}
}

// Many workers racing for a small budget spend exactly the budget.
func TestCandidateFallback_ConcurrentWorkersSpendExactlyTheBudget(t *testing.T) {
	f := newFallbackFixture(t, 3)
	var ids []string
	for i := range 12 {
		ids = append(ids, f.book(t, fmt.Sprintf("Lost Title Number %02d", i)).ID)
	}
	res := f.run(t, ids...)
	if got := f.google.calls.Load(); got != 3 {
		t.Fatalf("Google Books calls = %d, want exactly 3", got)
	}
	deferred := 0
	for _, r := range res {
		if r.Status == candidateStatusDeferred {
			deferred++
		}
	}
	if deferred != 9 {
		t.Fatalf("deferred = %d, want 9", deferred)
	}
}

// The scheduled selection picks up a book a fallback provider still owes an
// answer, caps Google-only books at today's remaining budget, and leaves out
// a gated (owner-manual-only) book.
func TestUnfetchedSelection_FallbackPendingBooks(t *testing.T) {
	f := newFallbackFixture(t, 0) // every Google lookup deferred
	owed := f.book(t, "Google Still Owes This")
	dw := f.book(t, "Doctor Who - Spare Parts")
	f.run(t, owed.ID, dw.ID)
	if got := f.google.calls.Load(); got != 0 {
		t.Fatalf("Google calls = %d, want 0 with a zero budget", got)
	}

	sel, err := unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, f.s.newFolderMemo(f.store), nil, 0)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if slices.Contains(sel.IDs, owed.ID) || sel.FallbackCapped != 1 {
		t.Fatalf("with no budget left: selected %v, capped %d; want the Google-owed book capped, not selected", sel.IDs, sel.FallbackCapped)
	}

	sel, err = unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, f.s.newFolderMemo(f.store), nil, 5)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if !slices.Contains(sel.IDs, owed.ID) || sel.FallbackPending != 1 {
		t.Fatalf("with budget: selected %v (pending %d); want the Google-owed book", sel.IDs, sel.FallbackPending)
	}
	if slices.Contains(sel.IDs, dw.ID) {
		t.Fatal("an owner-manual-only book was selected for a fallback lookup")
	}
}
