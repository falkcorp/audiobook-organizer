// file: internal/plugins/maintenance/chapters_backfill_test.go
// guid: 8a41c0e6-52b7-4d93-9f18-7c3ea05b61d4

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/stretchr/testify/require"
)

// ── fixtures ────────────────────────────────────────────────────────────────
//
// Helper names are prefixed chbf* because this package's tests share one
// namespace and a generic name (seedBook, fakeProbe) collides with a sibling
// file's helper the moment two are added in the same week.

// chbfChapters is the probe result the fake returns for a book WITH markers.
// Six chapters on a cumulative timeline, mirroring the shape a real m4b yields.
func chbfChapters() []audioutil.Chapter {
	out := make([]audioutil.Chapter, 6)
	var start float64
	for i := range out {
		end := start + float64(600+i*30)
		out[i] = audioutil.Chapter{
			ID: i, StartSec: start, EndSec: end, Title: fmt.Sprintf("Chapter %d", i+1),
		}
		start = end
	}
	return out
}

// chbfProbeSpy replaces probeChaptersFn and records what it was asked to probe.
// Counting is atomic because RunItems fans out over runtime.NumCPU() workers.
type chbfProbeSpy struct {
	calls  atomic.Int64
	result []audioutil.Chapter
	err    error
}

func (s *chbfProbeSpy) install(t *testing.T) {
	t.Helper()
	prev := probeChaptersFn
	probeChaptersFn = func(_ context.Context, _, _ string) ([]audioutil.Chapter, error) {
		s.calls.Add(1)
		return s.result, s.err
	}
	t.Cleanup(func() { probeChaptersFn = prev })
}

// chbfStubFFprobe makes lookupFFprobeFn succeed without a real binary on PATH,
// so these tests do not depend on the host having ffmpeg installed.
func chbfStubFFprobe(t *testing.T) {
	t.Helper()
	prev := lookupFFprobeFn
	lookupFFprobeFn = func() (string, error) { return "/usr/bin/ffprobe", nil }
	t.Cleanup(func() { lookupFFprobeFn = prev })
}

// chbfSeedBook creates a book with nFiles book_file rows and returns its ID.
func chbfSeedBook(t *testing.T, s *database.PebbleStore, title string, nFiles int) string {
	t.Helper()
	bk, err := s.CreateBook(&database.Book{Title: title, FilePath: "/lib/" + title})
	if err != nil {
		t.Fatalf("CreateBook(%s): %v", title, err)
	}
	for i := range nFiles {
		bf := &database.BookFile{
			BookID:   bk.ID,
			FilePath: fmt.Sprintf("/lib/%s/track%02d.m4b", title, i),
		}
		if err := s.CreateBookFile(bf); err != nil {
			t.Fatalf("CreateBookFile(%s/%d): %v", title, i, err)
		}
	}
	return bk.ID
}

// chbfDecorator mirrors the *server.indexedStore decorator the server installed
// until 07-S3: it embeds database.Store and opts into the unwrap contract, so
// ONLY the methods on database.Store are promoted. The chapter methods are not
// on that interface, which means a bare `store.(chapterPersister)` fails
// through this wrapper exactly as it did in production then, and would behind
// any decorator now.
//
// 🔴 EVERY TEST HERE RUNS THROUGH THIS WRAPPER, deliberately. The op originally
// shipped with a bare assertion and a green suite, because the suite handed it a
// raw *PebbleStore that production did not use — the (since removed) decorator
// was installed at server_lifecycle.go:290. The first real run refused outright. Testing against
// the undecorated store is what made that possible, so the undecorated path is
// no longer reachable from these tests.
type chbfDecorator struct {
	database.Store
}

func (d *chbfDecorator) Unwrap() database.Store { return d.Store }

// Compile-time proof the wrapper advertises the unwrap capability, the same
// guard the removed indexedStore carried.
var _ database.StoreUnwrapper = (*chbfDecorator)(nil)

// chbfRun executes the op against store with the given params, THROUGH the
// production-shaped decorator.
func chbfRun(t *testing.T, s *database.PebbleStore, params chaptersBackfillParams) error {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	p := &Plugin{deps: fakeDeps{store: &chbfDecorator{Store: s}}}
	return p.runChaptersBackfill(context.Background(), raw, &fakeReporter{})
}

func chbfStore(t *testing.T) *database.PebbleStore {
	t.Helper()
	s, err := database.NewPebbleStoreInMemory(t.TempDir())
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.WaitForWarmup()
	return s
}

// ── case 1: the happy path, asserted by VALUE not by count ──────────────────
//
// Asserting only len(chapters) > 1 would pass against a handler that wrote six
// zero-length chapters, which is the exact class of "plausible but wrong" this
// op exists to remove. Every field of every chapter is compared to what the
// probe returned.
func TestChaptersBackfill_SingleFileWithMarkers_PersistsVerbatim(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	id := chbfSeedBook(t, s, "Deadly Jobs", 1)

	if err := chbfRun(t, s, chaptersBackfillParams{Apply: true}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	got, err := s.GetChaptersForBook(id)
	if err != nil {
		t.Fatalf("GetChaptersForBook: %v", err)
	}
	want := chbfChapters()
	if len(got) != len(want) {
		t.Fatalf("persisted %d chapters, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].ID != want[i].ID ||
			got[i].StartSec != want[i].StartSec ||
			got[i].EndSec != want[i].EndSec ||
			got[i].Title != want[i].Title {
			t.Fatalf("chapter %d = %+v, want %+v", i, got[i], want[i])
		}
		if got[i].Source != chaptersource.Embedded {
			t.Fatalf("chapter %d source = %q, want %q: the backfill reads the container's own markers", i, got[i].Source, chaptersource.Embedded)
		}
	}
	// The timeline must be cumulative and gapless — a chapter list that does not
	// chain is unnavigable even when every individual row looks reasonable.
	for i := 1; i < len(got); i++ {
		if got[i].StartSec != got[i-1].EndSec {
			t.Fatalf("chapter %d starts at %v but %d ended at %v — timeline has a gap",
				i, got[i].StartSec, i-1, got[i-1].EndSec)
		}
	}
}

// ── case 2: dry run writes NOTHING ──────────────────────────────────────────
func TestChaptersBackfill_DryRunPersistsNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	id := chbfSeedBook(t, s, "Dry Run Book", 1)

	if err := chbfRun(t, s, chaptersBackfillParams{Apply: false}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	// The probe MUST have run — a dry run that silently skipped the measurement
	// would report "0 would persist" and look identical to a clean library.
	if spy.calls.Load() == 0 {
		t.Fatal("dry run never probed anything, so its report measures nothing")
	}
	got, err := s.GetChaptersForBook(id)
	if err != nil {
		t.Fatalf("GetChaptersForBook: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("dry run persisted %d chapters; it must write nothing", len(got))
	}
}

// ── case 3: already-extracted books are not re-probed ───────────────────────
//
// Asserted on the PROBE COUNT, not on the stored value. Checking only that the
// chapters are unchanged would also pass if the op re-probed every book on
// every run and happened to write the same bytes back — which is the expensive
// bug, not the cheap one.
func TestChaptersBackfill_AlreadyPersisted_SkipsWithoutProbing(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	id := chbfSeedBook(t, s, "Already Done", 1)
	seeded := []database.Chapter{{ID: 0, StartSec: 0, EndSec: 42, Title: "pre-existing", Source: chaptersource.Unknown}}
	if err := s.SaveChaptersForBook(id, seeded); err != nil {
		t.Fatalf("SaveChaptersForBook: %v", err)
	}

	if err := chbfRun(t, s, chaptersBackfillParams{Apply: true}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	if n := spy.calls.Load(); n != 0 {
		t.Fatalf("probed %d times for a book that already had chapters; want 0", n)
	}
	got, err := s.GetChaptersForBook(id)
	if err != nil {
		t.Fatalf("GetChaptersForBook: %v", err)
	}
	if len(got) != 1 || got[0].Title != "pre-existing" {
		t.Fatalf("existing chapters were overwritten: %+v", got)
	}
}

// ── case 4: no markers → nothing written, AND the re-probe is pinned ────────
//
// The second half of this test documents an accepted trade-off rather than a
// desirable behaviour: SaveChaptersForBook deletes on an empty slice, so
// "probed, found none" is byte-identical to "never probed" and a second run
// pays the probe again. If someone later wires a durable freshness stamp, this
// assertion is the one that must change — and it will fail loudly rather than
// letting the stamp go silently unused.
func TestChaptersBackfill_NoMarkers_WritesNothingAndReprobes(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: nil} // a container with no embedded markers
	spy.install(t)

	s := chbfStore(t)
	id := chbfSeedBook(t, s, "No Markers", 1)

	if err := chbfRun(t, s, chaptersBackfillParams{Apply: true}); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	got, err := s.GetChaptersForBook(id)
	if err != nil {
		t.Fatalf("GetChaptersForBook: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("persisted %d chapters for a book with no markers; want 0", len(got))
	}
	if spy.calls.Load() != 1 {
		t.Fatalf("run 1 probed %d times, want exactly 1", spy.calls.Load())
	}

	if err := chbfRun(t, s, chaptersBackfillParams{Apply: true}); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if n := spy.calls.Load(); n != 2 {
		t.Fatalf("after a second run the probe count is %d, want 2 — the accepted "+
			"re-probe of markerless books is no longer happening; if a durable "+
			"'probed, found none' marker was added, update this test to assert it", n)
	}
}

// ── case 5: multi-file books are skipped entirely ───────────────────────────
//
// Pins the scoping decision. A multi-file book's persisted chapters would be
// byte-identical to the mapper's live synthesis, so writing them changes no
// response while creating a staleness hazard the read path cannot detect.
// Asserted on the probe count so a future change that merely declines to WRITE
// (while still paying the ffprobe) also fails here.
func TestChaptersBackfill_MultiFileBook_NeverProbedOrWritten(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	multi := chbfSeedBook(t, s, "Multi File", 6)
	// A single-file control in the same run: without it, a bug that skipped
	// EVERY book would pass this test.
	single := chbfSeedBook(t, s, "Single Control", 1)

	if err := chbfRun(t, s, chaptersBackfillParams{Apply: true}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	if got, _ := s.GetChaptersForBook(multi); len(got) != 0 {
		t.Fatalf("multi-file book got %d persisted chapters; want 0", len(got))
	}
	if got, _ := s.GetChaptersForBook(single); len(got) != 6 {
		t.Fatalf("single-file control got %d chapters, want 6 — the op skipped "+
			"everything, so the multi-file assertion above proves nothing", len(got))
	}
	if n := spy.calls.Load(); n != 1 {
		t.Fatalf("probe ran %d times; want exactly 1 (the single-file control only) "+
			"— the multi-file book is paying for an ffprobe it never uses", n)
	}
}

// ── case 6b: the decorator chain is walked, not asserted through ────────────
//
// 🔴 THE BUG THIS PINS SHIPPED. Production wrapped the store in
// *server.indexedStore (server_lifecycle.go:290, removed in 07-S3), which embedded
// database.Store and therefore promoted only that interface's methods. The chapter methods are not
// on it, so the op's original bare `store.(chapterPersister)` failed at runtime
// with "store is *server.indexedStore, which does not persist chapters" — while
// every test passed, because the tests handed it a raw *PebbleStore.
//
// This test wraps the store TWICE. One layer would pass against an
// implementation that unwraps exactly once; the chain has to actually be walked.
func TestChaptersBackfill_ResolvesChapterStoreThroughDecoratorChain(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	id := chbfSeedBook(t, s, "Behind Two Wrappers", 1)

	doubled := &chbfDecorator{Store: &chbfDecorator{Store: s}}
	p := &Plugin{deps: fakeDeps{store: doubled}}
	raw, err := json.Marshal(chaptersBackfillParams{Apply: true})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := p.runChaptersBackfill(context.Background(), raw, &fakeReporter{}); err != nil {
		t.Fatalf("op refused to run behind a decorator chain: %v", err)
	}

	got, err := s.GetChaptersForBook(id)
	if err != nil {
		t.Fatalf("GetChaptersForBook: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("persisted %d chapters through the decorator chain, want 6", len(got))
	}
}

// ── case 6: a missing ffprobe is a hard failure, not a clean run ────────────
func TestChaptersBackfill_NoFFprobe_RefusesToRun(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	prev := lookupFFprobeFn
	lookupFFprobeFn = func() (string, error) { return "", audioutil.ErrFFprobeNotAvailable }
	t.Cleanup(func() { lookupFFprobeFn = prev })

	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	chbfSeedBook(t, s, "Unreachable", 1)

	err := chbfRun(t, s, chaptersBackfillParams{Apply: true})
	if err == nil {
		t.Fatal("op reported success without ffprobe — a run that could not measure " +
			"anything must not look like a library with no markers")
	}
	if spy.calls.Load() != 0 {
		t.Fatalf("probed %d times after the ffprobe lookup failed", spy.calls.Load())
	}
}

// ── case 7: BookIDs restricts the run to an explicit cohort ─────────────────
//
// This is how the op is exercised against the 'job' test cohort before any
// whole-library pass, so the restriction is asserted rather than assumed.
func TestChaptersBackfill_BookIDsRestrictsScope(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	inScope := chbfSeedBook(t, s, "In Cohort", 1)
	outOfScope := chbfSeedBook(t, s, "Out Of Cohort", 1)

	if err := chbfRun(t, s, chaptersBackfillParams{
		Apply: true, BookIDs: []string{inScope},
	}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	if got, _ := s.GetChaptersForBook(inScope); len(got) != 6 {
		t.Fatalf("in-scope book got %d chapters, want 6", len(got))
	}
	if got, _ := s.GetChaptersForBook(outOfScope); len(got) != 0 {
		t.Fatalf("out-of-scope book got %d chapters; the BookIDs restriction leaked", len(got))
	}
}

// TestChaptersBackfill_BookIDsCamelCaseAlias_StillDecodes covers the
// 2026-09-25 snake_case naming sweep: BookIDs is now tagged `book_ids`, but a
// caller sending the old `bookIds` key must still be honored.
func TestChaptersBackfill_BookIDsCamelCaseAlias_StillDecodes(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	inScope := chbfSeedBook(t, s, "In Cohort", 1)
	outOfScope := chbfSeedBook(t, s, "Out Of Cohort", 1)

	raw := json.RawMessage(fmt.Sprintf(`{"apply": true, "bookIds": [%q]}`, inScope))
	p := &Plugin{deps: fakeDeps{store: &chbfDecorator{Store: s}}}
	if err := p.runChaptersBackfill(context.Background(), raw, &fakeReporter{}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	if got, _ := s.GetChaptersForBook(inScope); len(got) != 6 {
		t.Fatalf("in-scope book got %d chapters, want 6", len(got))
	}
	if got, _ := s.GetChaptersForBook(outOfScope); len(got) != 0 {
		t.Fatalf("out-of-scope book got %d chapters; the legacy bookIds alias leaked scope", len(got))
	}
}

// TestChaptersBackfill_ResumedRunWithLegacyAlias_NotFlaggedAsConflict covers
// the checkpoint/resume interaction: requeueInPlace (internal/operations/
// registry/resume.go) merges the checkpoint's JSON overlay onto the
// ORIGINAL request params key-wise (mergeJSONParams), so a run that was
// originally submitted with the legacy `bookIds` alias resumes with BOTH
// `bookIds` (the original, unsorted) and `book_ids` (the checkpoint's
// canonical, SORTED copy — see sort.Strings(ids) in runChaptersBackfill)
// present in the same params blob. That must not be treated as the two
// aliases disagreeing.
func TestChaptersBackfill_ResumedRunWithLegacyAlias_NotFlaggedAsConflict(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	b1 := chbfSeedBook(t, s, "B One", 1)
	b2 := chbfSeedBook(t, s, "B Two", 1)

	// Simulates the merged params a resumed run actually receives: the
	// checkpoint's book_ids arrives SORTED and the original bookIds survives
	// in its original (here, deliberately reversed) order.
	sortedIDs := []string{b1, b2}
	sort.Strings(sortedIDs)
	reversedIDs := []string{sortedIDs[1], sortedIDs[0]}

	rawStr := fmt.Sprintf(`{"apply": true, "book_ids": [%q, %q], "bookIds": [%q, %q]}`,
		sortedIDs[0], sortedIDs[1], reversedIDs[0], reversedIDs[1])
	p := &Plugin{deps: fakeDeps{store: &chbfDecorator{Store: s}}}
	if err := p.runChaptersBackfill(context.Background(), json.RawMessage(rawStr), &fakeReporter{}); err != nil {
		t.Fatalf("runChaptersBackfill: unexpected error on a resumed-run-shaped params blob: %v", err)
	}

	if got, _ := s.GetChaptersForBook(b1); len(got) != 6 {
		t.Fatalf("book1 got %d chapters, want 6", len(got))
	}
	if got, _ := s.GetChaptersForBook(b2); len(got) != 6 {
		t.Fatalf("book2 got %d chapters, want 6", len(got))
	}
}

// TestChaptersBackfill_BookIDsConflictingAliases_Errors matches the
// conflict-is-an-error contract established by parseAuthorOpDryRun in
// author.go: sending both spellings with disagreeing values must fail
// loudly rather than silently pick one.
func TestChaptersBackfill_BookIDsConflictingAliases_Errors(t *testing.T) {
	chbfStubFFprobe(t)
	s := chbfStore(t)

	raw := json.RawMessage(`{"apply": true, "book_ids": ["a"], "bookIds": ["b"]}`)
	p := &Plugin{deps: fakeDeps{store: &chbfDecorator{Store: s}}}
	err := p.runChaptersBackfill(context.Background(), raw, &fakeReporter{})
	if err == nil {
		t.Fatal("expected an error when book_ids and bookIds disagree, got nil")
	}
	if !strings.Contains(err.Error(), "book_ids and bookIds disagree") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// ── case 9: the progress label must report the work actually done ───────────
//
// The label is the ONLY feedback a whole-library run gives for hours. The first
// cohort run printed "persist=0 markers=0" on every line while genuinely
// persisting 33 books, which reads as total failure to anyone watching. Two
// separate defects produced that:
//
//  1. the label read c.persisted, which is 0 by definition in a dry run, and
//  2. registry.RunItems computes the label BEFORE invoking the work function
//     and reuses that pre-work string for the post-completion UpdateProgress,
//     so every line reports the state from before its own item ran.
//
// (2) lives in shared infrastructure used by every op and is filed separately;
// this op defends against both by reporting the eligible-book count, which is
// incremented in BOTH modes, and by asserting the LAST label is non-zero.
type chbfLabelReporter struct {
	fakeReporter
	mu     chan struct{}
	labels []string
}

func newCHBFLabelReporter() *chbfLabelReporter {
	return &chbfLabelReporter{mu: make(chan struct{}, 1)}
}

func (r *chbfLabelReporter) UpdateProgress(_, _ int, label string) error {
	r.mu <- struct{}{}
	r.labels = append(r.labels, label)
	<-r.mu
	return nil
}

func chbfRunWith(t *testing.T, s *database.PebbleStore, params chaptersBackfillParams, rep *chbfLabelReporter) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	p := &Plugin{deps: fakeDeps{store: &chbfDecorator{Store: s}}}
	if err := p.runChaptersBackfill(context.Background(), raw, rep); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}
}

func TestChaptersBackfill_ProgressLabelReportsEligibleCount(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	for _, apply := range []bool{false, true} {
		name := "dryRun"
		if apply {
			name = "apply"
		}
		t.Run(name, func(t *testing.T) {
			chbfStubFFprobe(t)
			spy := &chbfProbeSpy{result: chbfChapters()}
			spy.install(t)

			s := chbfStore(t)
			const n = 12
			for i := range n {
				chbfSeedBook(t, s, fmt.Sprintf("Labelled Book %02d", i), 1)
			}

			rep := newCHBFLabelReporter()
			chbfRunWith(t, s, chaptersBackfillParams{Apply: apply}, rep)

			if len(rep.labels) < n {
				t.Fatalf("got %d progress labels for %d books", len(rep.labels), n)
			}
			// The LAST per-item label must account for every eligible book.
			// Asserting merely "non-zero" passes against the pre-fix code,
			// which reached persist=2 of 12 — the tripwire has to be the
			// full count or it does not detect the defect it was written for.
			want := fmt.Sprintf("eligible=%d chapters=%d", n, n*len(chbfChapters()))
			last := rep.labels[len(rep.labels)-2] // -1 is the final summary line
			if !strings.Contains(last, want) {
				t.Fatalf("final per-item label = %q, want it to contain %q\n"+
					"a label that lags the work it describes makes a multi-hour "+
					"run look like it is doing nothing", last, want)
			}
		})
	}
}

// ── case 10: the fallback must fire on a MISSING path, not only an EMPTY one ──
//
// 🔴 THE DEFECT THIS GUARDS. Path resolution originally fell back to
// Book.FilePath only when the BookFile row's path was the empty string. A
// move/organize updates Book.FilePath and leaves the BookFile row pointing at
// the old location, so the common failure is a path that is POPULATED and
// WRONG — which sailed past the emptiness check and died inside ffprobe, where
// it was tallied as a probe failure rather than the resolution failure it was.
//
// Measured on production 2026-08-13, whole-library dry run: probe-failed=16130,
// 33.7% of single-file books. An independent `test -e` sweep over a 400-book
// random sample agreed at 88/295 = 29.8%, ruling out ffprobe concurrency
// exhaustion as the cause. Of those 88, 86 had a Book.FilePath that WAS a
// regular file on disk — i.e. ~97% were recoverable and were being discarded.
//
// 🔴 THESE CASES USE REAL FILES ON DISK, unlike every other test in this file.
// That is load-bearing, not incidental: the other cases seed synthetic paths
// like /lib/Title/track00.m4b that have never existed, so to them EVERY path is
// missing and a fallback keyed on existence is indistinguishable from one keyed
// on emptiness. A suite of synthetic paths cannot detect this bug in either
// direction, which is exactly how it shipped.
//
// The assertion is on WHICH PATH THE PROBE RECEIVED, not on whether chapters
// landed. The stub returns chapters for any input, so "chapters were persisted"
// is satisfied by the pre-fix code in the both-exist case and would not fail.
type chbfPathSpy struct {
	mu     chan struct{}
	paths  []string
	result []audioutil.Chapter
}

func (s *chbfPathSpy) install(t *testing.T) {
	t.Helper()
	s.mu = make(chan struct{}, 1)
	prev := probeChaptersFn
	probeChaptersFn = func(_ context.Context, _, path string) ([]audioutil.Chapter, error) {
		s.mu <- struct{}{}
		s.paths = append(s.paths, path)
		<-s.mu
		return s.result, nil
	}
	t.Cleanup(func() { probeChaptersFn = prev })
}

// chbfSeedBookAt creates a single-file book with explicitly chosen paths, so a
// test can make the BookFile path and the Book path disagree.
func chbfSeedBookAt(t *testing.T, s *database.PebbleStore, title, bookPath, bookFilePath string) string {
	t.Helper()
	bk, err := s.CreateBook(&database.Book{Title: title, FilePath: bookPath})
	if err != nil {
		t.Fatalf("CreateBook(%s): %v", title, err)
	}
	if err := s.CreateBookFile(&database.BookFile{BookID: bk.ID, FilePath: bookFilePath}); err != nil {
		t.Fatalf("CreateBookFile(%s): %v", title, err)
	}
	return bk.ID
}

// chbfTouch creates an empty regular file and returns its path.
func chbfTouch(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", p, err)
	}
	return p
}

func TestChaptersBackfill_FallsBackWhenBookFilePathIsMissingNotOnlyEmpty(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore and real files; skipped in -short")
	}

	tmp := t.TempDir()
	realBook := chbfTouch(t, tmp, "organized.m4b")
	realBookFile := chbfTouch(t, tmp, "authoritative.m4b")
	missing := filepath.Join(tmp, "moved-away.m4b") // deliberately never created

	cases := []struct {
		name         string
		bookPath     string
		bookFilePath string
		wantProbed   string
		wantRecover  int // expected recovered-via-book-path count
		why          string
	}{{
		name:         "bookfile path missing, book path resolves",
		bookPath:     realBook,
		bookFilePath: missing,
		wantProbed:   realBook,
		wantRecover:  1,
		why:          "the 16,130-book production case: populated but stale",
	}, {
		name:         "both resolve",
		bookPath:     realBook,
		bookFilePath: realBookFile,
		wantProbed:   realBookFile,
		wantRecover:  0,
		why: "the BookFile row is the more specific source and must WIN when it " +
			"resolves; silently preferring whichever was checked last would " +
			"reroute every book in the library, not just the broken ones",
	}, {
		name:         "neither resolves",
		bookPath:     missing,
		bookFilePath: missing,
		wantProbed:   missing,
		wantRecover:  0,
		why: "with no working alternative the original path is kept and the " +
			"failure is still counted as a probe failure — the fallback must " +
			"not invent a resolution it does not have",
	}, {
		name:         "book path is a directory",
		bookPath:     tmp,
		bookFilePath: missing,
		wantProbed:   missing,
		wantRecover:  0,
		why: "a multi-file book's Book.FilePath is its FOLDER; handing a " +
			"directory to ffprobe yields a confusing decode error instead of " +
			"a clean skip, so existence alone is not a sufficient test",
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chbfStubFFprobe(t)
			spy := &chbfPathSpy{result: chbfChapters()}
			spy.install(t)

			s := chbfStore(t)
			chbfSeedBookAt(t, s, "Relocated Book", tc.bookPath, tc.bookFilePath)

			rep := newCHBFLabelReporter()
			chbfRunWith(t, s, chaptersBackfillParams{Apply: true}, rep)

			if len(spy.paths) != 1 {
				t.Fatalf("probed %d paths, want exactly 1: %v", len(spy.paths), spy.paths)
			}
			if spy.paths[0] != tc.wantProbed {
				t.Fatalf("probed %q, want %q\n%s", spy.paths[0], tc.wantProbed, tc.why)
			}

			// The fallback count must be reported SEPARATELY and never folded
			// into the persisted total: these rows are written from a secondary
			// path source, and if that source is ever wrong there has to be a
			// way to identify the affected books after the fact.
			summary := rep.labels[len(rep.labels)-1]
			want := fmt.Sprintf("recovered-via-book-path=%d", tc.wantRecover)
			if !strings.Contains(summary, want) {
				t.Fatalf("summary = %q, want it to contain %q", summary, want)
			}
		})
	}
}

// ── case 11: resume ─────────────────────────────────────────────────────────
//
// maintenance.chapters-backfill carries the longest Timeout in the codebase
// (24h) over a whole-library enumeration, so an interrupted run used to throw
// away a day of ffprobe work under ResumePolicy=Drop. It is now ResumeRestart
// with a contiguous-completion watermark.
//
// The tests below assert the two properties that make that safe — the prefix is
// really skipped, and the checkpoint carries the WHOLE parameter set — plus the
// two ways the watermark can be wrong: a stale index past the end, and a Limit
// that forgets what earlier attempts already wrote.

// chbfCheckpointSpy captures every checkpoint payload the op writes. The
// embedded fakeReporter discards them, which is the behaviour every other test
// here wants; resume is the one property that cannot be observed without them.
type chbfCheckpointSpy struct {
	fakeReporter
	mu     sync.Mutex
	states []chaptersBackfillParams
}

func (r *chbfCheckpointSpy) Checkpoint(state any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := state.(chaptersBackfillParams); ok {
		r.states = append(r.states, p)
	}
	return nil
}

func (r *chbfCheckpointSpy) last(t *testing.T) chaptersBackfillParams {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.states) == 0 {
		t.Fatal("no checkpoint was written; a ResumeRestart op that never " +
			"checkpoints resumes from zero, which is the bug this replaced")
	}
	return r.states[len(r.states)-1]
}

func chbfRunSpying(t *testing.T, s *database.PebbleStore, params chaptersBackfillParams) *chbfCheckpointSpy {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	rep := &chbfCheckpointSpy{}
	p := &Plugin{deps: fakeDeps{store: &chbfDecorator{Store: s}}}
	if err := p.runChaptersBackfill(context.Background(), raw, rep); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}
	return rep
}

// chbfSeedSorted seeds n books and returns their IDs in the SAME order the op
// processes them, which is sorted order — not creation order.
func chbfSeedSorted(t *testing.T, s *database.PebbleStore, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := range n {
		ids = append(ids, chbfSeedBook(t, s, fmt.Sprintf("Book %02d", i), 1))
	}
	sort.Strings(ids)
	return ids
}

// ResumeFrom must skip exactly the completed prefix — no more, no less.
//
// Asserted by CHAPTER STATE rather than by probe count, because a probe count
// alone passes against an op that probed everything and wrote nothing.
func TestChaptersBackfill_ResumeFromSkipsExactlyTheCompletedPrefix(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	(&chbfProbeSpy{result: chbfChapters()}).install(t)

	s := chbfStore(t)
	const total, skip = 5, 2
	ids := chbfSeedSorted(t, s, total)

	chbfRunSpying(t, s, chaptersBackfillParams{Apply: true, ResumeFrom: skip})

	for i, id := range ids {
		got, _ := s.GetChaptersForBook(id)
		if i < skip && len(got) != 0 {
			t.Fatalf("book %d (below the watermark) got %d chapters; the resume "+
				"prefix was re-processed, so resuming buys nothing", i, len(got))
		}
		if i >= skip && len(got) != 6 {
			t.Fatalf("book %d (at or above the watermark) got %d chapters, want 6; "+
				"the resume slice skipped work that was never done", i, len(got))
		}
	}
}

// The checkpoint must carry EVERY field, not just the watermark.
//
// Checkpoint JSON is merged into the resumed run's params, so any field omitted
// here comes back as its zero value. Dropping Apply silently downgrades a live
// run to a dry run on restart; dropping BookIDs widens a bounded cohort run to
// the whole library. Both failures look like success.
func TestChaptersBackfill_CheckpointCarriesEveryParamNotJustTheWatermark(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	(&chbfProbeSpy{result: chbfChapters()}).install(t)

	s := chbfStore(t)
	ids := chbfSeedSorted(t, s, 3)
	cohort := []string{ids[0], ids[1]}

	rep := chbfRunSpying(t, s, chaptersBackfillParams{
		Apply: true, Limit: 7, BookIDs: cohort,
	})
	got := rep.last(t)

	if !got.Apply {
		t.Fatal("checkpoint dropped Apply: a restart would silently become a dry run")
	}
	if got.Limit != 7 {
		t.Fatalf("checkpoint Limit = %d, want 7: a restart would lose the write cap", got.Limit)
	}
	if len(got.BookIDs) != len(cohort) {
		t.Fatalf("checkpoint BookIDs = %v, want %v: a restart would widen a "+
			"2-book cohort run to the whole library", got.BookIDs, cohort)
	}
	if got.ResumeFrom != len(cohort) {
		t.Fatalf("checkpoint ResumeFrom = %d, want %d (all cohort items completed)",
			got.ResumeFrom, len(cohort))
	}
	if got.AlreadyPersisted != len(cohort) {
		t.Fatalf("checkpoint AlreadyPersisted = %d, want %d: without the running "+
			"total, Limit resets to full budget on every restart",
			got.AlreadyPersisted, len(cohort))
	}
}

// A watermark past the end must not be trusted.
//
// Books deleted between attempts shorten the list, so a stored watermark can
// exceed it. Slicing on that index panics; trusting it silently reports success
// having examined nothing.
func TestChaptersBackfill_ResumeFromPastTheEndIsClampedNotFatal(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	chbfSeedSorted(t, s, 3)

	chbfRunSpying(t, s, chaptersBackfillParams{Apply: true, ResumeFrom: 99})

	if n := spy.calls.Load(); n != 0 {
		t.Fatalf("probed %d books past an exhausted watermark, want 0", n)
	}
}

// Limit is a cap on the OPERATION, not on each attempt.
//
// Asserted at the saturated boundary (AlreadyPersisted >= Limit) rather than
// mid-budget, because the budget check reads a counter that several workers
// evaluate concurrently: partway through, the exact number of writes that slip
// past is racy, while "already over budget" is deterministic for every worker.
func TestChaptersBackfill_LimitCountsWritesFromEarlierAttempts(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	(&chbfProbeSpy{result: chbfChapters()}).install(t)

	s := chbfStore(t)
	ids := chbfSeedSorted(t, s, 4)

	chbfRunSpying(t, s, chaptersBackfillParams{
		Apply: true, Limit: 3, AlreadyPersisted: 3,
	})

	for i, id := range ids {
		if got, _ := s.GetChaptersForBook(id); len(got) != 0 {
			t.Fatalf("book %d was written with the limit already spent by earlier "+
				"attempts (%d chapters); limit=3 became an unbounded 3-per-restart",
				i, len(got))
		}
	}
}

// chbfReversingStore hands back ListBookIDs in DESCENDING order.
//
// Both production stores enumerate ascending today, so the sort in
// runChaptersBackfill is invisible against either of them — the guarantee it
// provides only becomes observable against a store that disagrees. This is that
// store. It is not hypothetical: ListBooksByITunesPID diverged between the
// Pebble and memdb paths and shipped (#2399), and a resume watermark counts
// positions, so an order change silently redefines what "already done" means.
type chbfReversingStore struct {
	database.Store
}

func (d *chbfReversingStore) Unwrap() database.Store { return d.Store }

func (d *chbfReversingStore) ListBookIDs() ([]string, error) {
	ids, err := d.Store.ListBookIDs()
	if err != nil {
		return nil, err
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	return ids, nil
}

// The watermark must mean the same books no matter what order the store
// enumerates in.
func TestChaptersBackfill_ResumeIsStableAgainstStoreEnumerationOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	(&chbfProbeSpy{result: chbfChapters()}).install(t)

	s := chbfStore(t)
	const total, skip = 5, 2
	ids := chbfSeedSorted(t, s, total)

	raw, err := json.Marshal(chaptersBackfillParams{Apply: true, ResumeFrom: skip})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	p := &Plugin{deps: fakeDeps{store: &chbfReversingStore{Store: s}}}
	if err := p.runChaptersBackfill(context.Background(), raw, &chbfCheckpointSpy{}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	// Same expectation as the ascending-store case: the two LOWEST ids are the
	// completed prefix. Without the sort, a descending store makes the same
	// watermark skip the two HIGHEST instead — the same number of books, a
	// different set, and no error anywhere.
	for i, id := range ids {
		got, _ := s.GetChaptersForBook(id)
		if i < skip && len(got) != 0 {
			t.Fatalf("book %d got %d chapters; with a descending store the "+
				"watermark selected a different set of books than it names", i, len(got))
		}
		if i >= skip && len(got) != 6 {
			t.Fatalf("book %d got %d chapters, want 6; the watermark skipped "+
				"books that were never processed", i, len(got))
		}
	}
}

// ── overwrite: repairing a WRONG stored timeline ────────────────────────────
//
// The skip-if-present rule that TestChaptersBackfill_AlreadyPersisted asserts is
// correct for a backfill and wrong for a repair, because nothing in this
// codebase distinguishes "has chapters" from "has correct chapters" — the skip
// below and mapper.go's loadChapters both test only len(stored) > 0. These
// tests pin the escape hatch and, just as importantly, its refusal.

func TestChaptersBackfill_Overwrite_ReplacesWrongStoredTimeline(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	id := chbfSeedBook(t, s, "Bad Timeline", 1)
	// The exact production shape: a zero-length chapter titled with the book's
	// own name, plus one spanning the whole container.
	bad := []database.Chapter{
		{ID: 0, StartSec: 0, EndSec: 0, Title: "Bad Timeline", Source: chaptersource.Unknown},
		{ID: 1, StartSec: 0, EndSec: 93042.568, Title: "Bad Timeline", Source: chaptersource.Unknown},
	}
	if err := s.SaveChaptersForBook(id, bad); err != nil {
		t.Fatalf("SaveChaptersForBook: %v", err)
	}

	if err := chbfRun(t, s, chaptersBackfillParams{
		Apply: true, Overwrite: true, BookIDs: []string{id},
	}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	if n := spy.calls.Load(); n != 1 {
		t.Fatalf("probed %d times under overwrite; want 1 — the stored-chapters "+
			"short-circuit must not apply", n)
	}
	got, err := s.GetChaptersForBook(id)
	if err != nil {
		t.Fatalf("GetChaptersForBook: %v", err)
	}
	want := chbfChapters()
	if len(got) != len(want) {
		t.Fatalf("stored %d chapters after overwrite, want %d (%+v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i].Title != want[i].Title || got[i].StartSec != want[i].StartSec {
			t.Fatalf("chapter %d = %+v, want %+v — the bad timeline survived", i, got[i], want[i])
		}
	}
}

// Overwrite repairs a wrong embedded or legacy timeline; it must never replace a
// set the detector or a provider wrote with the container's own markers, which
// rank below them on the ladder. The legacy and embedded books beside them ARE
// replaced, so the test shows the skip is about the source and not the cohort.
func TestChaptersBackfill_Overwrite_NeverReplacesDetectedOrProviderSets(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	set := func(src string) []database.Chapter {
		return []database.Chapter{
			{ID: 0, StartSec: 0, EndSec: 300, Title: "Gotham Overture", Source: src},
			{ID: 1, StartSec: 300, EndSec: 900, Title: "Arkham Intermezzo", Source: src},
		}
	}
	protected := map[string]string{
		"detected": chaptersource.Detected,
		"provider": chaptersource.Provider("audnexus"),
	}
	replaceable := map[string]string{
		"embedded": chaptersource.Embedded,
		"legacy":   chaptersource.Unknown,
	}
	ids := map[string]string{}
	var all []string
	for name, src := range protected {
		ids[name] = chbfSeedBook(t, s, "Protected "+name, 1)
		if err := s.SaveChaptersForBook(ids[name], set(src)); err != nil {
			t.Fatal(err)
		}
		all = append(all, ids[name])
	}
	for name, src := range replaceable {
		ids[name] = chbfSeedBook(t, s, "Replaceable "+name, 1)
		if err := s.SaveChaptersForBook(ids[name], set(src)); err != nil {
			t.Fatal(err)
		}
		all = append(all, ids[name])
	}

	if err := chbfRun(t, s, chaptersBackfillParams{Apply: true, Overwrite: true, BookIDs: all}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	for name, src := range protected {
		got, err := s.GetChaptersForBook(ids[name])
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Title != "Gotham Overture" || database.ChapterSetSource(got) != src {
			t.Errorf("%s set was replaced under overwrite: %+v", name, got)
		}
	}
	for name := range replaceable {
		got, err := s.GetChaptersForBook(ids[name])
		if err != nil {
			t.Fatal(err)
		}
		if database.ChapterSetSource(got) != chaptersource.Embedded || got[0].Title == "Gotham Overture" {
			t.Errorf("%s set should have been replaced by the embedded markers: %+v", name, got)
		}
	}
	if n := spy.calls.Load(); n != int64(len(replaceable)) {
		t.Errorf("probed %d times; want %d (the protected books are skipped before the file is read)", n, len(replaceable))
	}
}

// Without the flag the SAME inputs must leave the bad timeline alone. This is
// the control for the test above: it proves the replacement is attributable to
// overwrite and not to the cohort or to apply.
func TestChaptersBackfill_WithoutOverwrite_LeavesWrongTimelineAlone(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	id := chbfSeedBook(t, s, "Bad Timeline", 1)
	bad := []database.Chapter{{ID: 0, StartSec: 0, EndSec: 0, Title: "Bad Timeline", Source: chaptersource.Unknown}}
	if err := s.SaveChaptersForBook(id, bad); err != nil {
		t.Fatalf("SaveChaptersForBook: %v", err)
	}

	if err := chbfRun(t, s, chaptersBackfillParams{
		Apply: true, BookIDs: []string{id},
	}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	if n := spy.calls.Load(); n != 0 {
		t.Fatalf("probed %d times without overwrite; want 0", n)
	}
	got, err := s.GetChaptersForBook(id)
	if err != nil {
		t.Fatalf("GetChaptersForBook: %v", err)
	}
	if len(got) != 1 || got[0].Title != "Bad Timeline" {
		t.Fatalf("stored chapters changed without overwrite: %+v", got)
	}
}

// 🔴 The guard. A library-wide overwrite is an unreviewable rewrite of every
// stored timeline, so the op must REFUSE rather than run — and refuse before
// touching the store, so a fat-fingered request cannot half-apply.
func TestChaptersBackfill_OverwriteWithoutBookIDs_Refuses(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	spy := &chbfProbeSpy{result: chbfChapters()}
	spy.install(t)

	s := chbfStore(t)
	id := chbfSeedBook(t, s, "Untouched", 1)
	seeded := []database.Chapter{{ID: 0, StartSec: 0, EndSec: 42, Title: "pre-existing", Source: chaptersource.Unknown}}
	if err := s.SaveChaptersForBook(id, seeded); err != nil {
		t.Fatalf("SaveChaptersForBook: %v", err)
	}

	err := chbfRun(t, s, chaptersBackfillParams{Apply: true, Overwrite: true})
	if err == nil {
		t.Fatal("library-wide overwrite was ACCEPTED; it must be refused")
	}
	if !strings.Contains(err.Error(), "book_ids") {
		t.Fatalf("refusal does not name the missing parameter: %v", err)
	}
	if n := spy.calls.Load(); n != 0 {
		t.Fatalf("refused run still probed %d files; the guard must run first", n)
	}
	got, err2 := s.GetChaptersForBook(id)
	if err2 != nil {
		t.Fatalf("GetChaptersForBook: %v", err2)
	}
	if len(got) != 1 || got[0].Title != "pre-existing" {
		t.Fatalf("refused run still mutated chapters: %+v", got)
	}
}

// Dropping Overwrite from the checkpoint would turn the unfinished half of a
// repair back into a skip-if-present pass — leaving every book past the
// watermark holding the timeline the run was started to replace, and reporting
// success. Same failure class as dropping Apply.
func TestChaptersBackfill_CheckpointCarriesOverwrite(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	(&chbfProbeSpy{result: chbfChapters()}).install(t)

	s := chbfStore(t)
	ids := chbfSeedSorted(t, s, 3)
	cohort := []string{ids[0], ids[1]}

	rep := chbfRunSpying(t, s, chaptersBackfillParams{
		Apply: true, Overwrite: true, BookIDs: cohort,
	})
	got := rep.last(t)

	if !got.Overwrite {
		t.Fatal("checkpoint dropped Overwrite: a resumed repair would silently " +
			"revert to skipping books that already have (wrong) chapters")
	}
}

// ── clearing a DEGENERATE timeline the container cannot restore ─────────────
//
// The first production cohort exposed the hole these cover: 21 of 31 books were
// repaired and 10 kept their junk, because `overwrite` could replace a wrong
// timeline but the no-markers branch returned before any write. Clearing lets
// mapper.go's live synthesis take over, which beats a stored zero-length stub.

func TestChaptersBackfill_Overwrite_ClearsDegenerateWhenContainerHasNoMarkers(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	(&chbfProbeSpy{result: nil}).install(t) // container carries no markers

	s := chbfStore(t)
	id := chbfSeedBook(t, s, "No Markers", 1)
	junk := []database.Chapter{
		{ID: 0, StartSec: 0, EndSec: 0, Title: "No Markers", Source: chaptersource.Unknown},
		{ID: 1, StartSec: 0, EndSec: 3600, Title: "No Markers", Source: chaptersource.Unknown},
	}
	if err := s.SaveChaptersForBook(id, junk); err != nil {
		t.Fatalf("SaveChaptersForBook: %v", err)
	}

	if err := chbfRun(t, s, chaptersBackfillParams{
		Apply: true, Overwrite: true, BookIDs: []string{id},
	}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	got, err := s.GetChaptersForBook(id)
	if err != nil {
		t.Fatalf("GetChaptersForBook: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("degenerate timeline survived a repair run: %+v — the reader "+
			"short-circuits on len(stored) > 0, so it still wins over synthesis", got)
	}
}

// 🔴 The guard that makes clearing safe. A book whose container LOST its markers
// still holds the only surviving copy of a GOOD timeline; deleting it would
// destroy data nothing can reconstruct. Clearing is gated on the stored list
// being broken on its face, never on Overwrite alone.
func TestChaptersBackfill_Overwrite_KeepsGoodTimelineWhenContainerHasNoMarkers(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	(&chbfProbeSpy{result: nil}).install(t)

	s := chbfStore(t)
	id := chbfSeedBook(t, s, "Markers Stripped", 1)
	good := []database.Chapter{
		{ID: 0, StartSec: 0, EndSec: 600, Title: "Chapter 1", Source: chaptersource.Unknown},
		{ID: 1, StartSec: 600, EndSec: 1200, Title: "Chapter 2", Source: chaptersource.Unknown},
		{ID: 2, StartSec: 1200, EndSec: 1800, Title: "Chapter 3", Source: chaptersource.Unknown},
	}
	if err := s.SaveChaptersForBook(id, good); err != nil {
		t.Fatalf("SaveChaptersForBook: %v", err)
	}

	if err := chbfRun(t, s, chaptersBackfillParams{
		Apply: true, Overwrite: true, BookIDs: []string{id},
	}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	got, err := s.GetChaptersForBook(id)
	if err != nil {
		t.Fatalf("GetChaptersForBook: %v", err)
	}
	if len(got) != len(good) {
		t.Fatalf("a GOOD stored timeline was deleted because the container no "+
			"longer has markers; that destroys the only surviving copy: %+v", got)
	}
}

// A dry run must not clear either.
func TestChaptersBackfill_OverwriteDryRun_DoesNotClear(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	(&chbfProbeSpy{result: nil}).install(t)

	s := chbfStore(t)
	id := chbfSeedBook(t, s, "Dry", 1)
	junk := []database.Chapter{{ID: 0, StartSec: 0, EndSec: 0, Title: "Dry", Source: chaptersource.Unknown}}
	if err := s.SaveChaptersForBook(id, junk); err != nil {
		t.Fatalf("SaveChaptersForBook: %v", err)
	}

	if err := chbfRun(t, s, chaptersBackfillParams{
		Apply: false, Overwrite: true, BookIDs: []string{id},
	}); err != nil {
		t.Fatalf("runChaptersBackfill: %v", err)
	}

	got, _ := s.GetChaptersForBook(id)
	if len(got) != 1 {
		t.Fatalf("a DRY RUN deleted stored chapters: %+v", got)
	}
}

func TestIsDegenerateTimeline(t *testing.T) {
	cases := []struct {
		name string
		in   []database.Chapter
		want bool
	}{
		{"empty is not degenerate", nil, false},
		{"zero-length chapter", []database.Chapter{
			{StartSec: 0, EndSec: 0}, {StartSec: 0, EndSec: 100}}, true},
		{"end before start", []database.Chapter{
			{StartSec: 100, EndSec: 50}}, true},
		{"all start at zero", []database.Chapter{
			{StartSec: 0, EndSec: 100}, {StartSec: 0, EndSec: 200}}, true},
		{"single whole-book chapter is FINE", []database.Chapter{
			{StartSec: 0, EndSec: 93042}}, false},
		{"ordinary timeline", []database.Chapter{
			{StartSec: 0, EndSec: 100}, {StartSec: 100, EndSec: 200}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDegenerateTimeline(tc.in); got != tc.want {
				t.Fatalf("isDegenerateTimeline(%+v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// Remove undoes a fill for the named books: it deletes what came from the file
// and nothing else, and a preview deletes nothing.
func TestChaptersBackfill_Remove_UndoesAFillAndKeepsOtherSets(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a real PebbleStore; skipped in -short")
	}
	chbfStubFFprobe(t)
	(&chbfProbeSpy{result: chbfChapters()}).install(t)
	s := chbfStore(t)
	filled := chbfSeedBook(t, s, "Batman: Hush", 1)
	other := chbfSeedBook(t, s, "Batman: Year One", 1)
	detected := chbfSeedBook(t, s, "The Killing Joke", 1)
	require.NoError(t, s.SaveChaptersForBook(detected, []database.Chapter{
		{ID: 0, EndSec: 10, Title: "One", Source: chaptersource.Detected},
	}))
	require.NoError(t, chbfRun(t, s, chaptersBackfillParams{Apply: true}))

	count := func(id string) int {
		chs, err := s.GetChaptersForBook(id)
		require.NoError(t, err)
		return len(chs)
	}
	want := len(chbfChapters())
	require.Equal(t, want, count(filled))

	named := []string{filled, detected}
	require.NoError(t, chbfRun(t, s, chaptersBackfillParams{Remove: true, BookIDs: named}))
	require.Equal(t, want, count(filled), "a preview removes nothing")

	require.NoError(t, chbfRun(t, s, chaptersBackfillParams{Remove: true, BookIDs: named, Apply: true}))
	require.Zero(t, count(filled))
	require.Equal(t, 1, count(detected), "a set the job never wrote stays")
	require.Equal(t, want, count(other), "a book that was not named stays")

	require.Error(t, chbfRun(t, s, chaptersBackfillParams{Remove: true, Apply: true}), "never the whole library")
	require.Error(t, chbfRun(t, s, chaptersBackfillParams{Remove: true, Overwrite: true, BookIDs: named, Apply: true}))
	require.Equal(t, want, count(other))

	// A restart that dropped Remove would fill the rest of the list instead.
	rep := chbfRunSpying(t, s, chaptersBackfillParams{Remove: true, BookIDs: named, Apply: true})
	require.True(t, rep.last(t).Remove)
}

// A file that can't be read is named in the run's own log: it may be a book
// that doesn't play.
func TestChaptersBackfill_NamesUnreadableFilesInTheRunLog(t *testing.T) {
	f := newT6G2Fakes(t)
	t6g2ChaptersFixture(t, f, "bat-1")
	(&chbfProbeSpy{err: errors.New("moov atom not found")}).install(t)
	h, err := t6g2Seeded(t, f, t6g2KindChaptersBackfill, `{"book_ids":["bat-1"]}`, `{"apply":true,"book_ids":["bat-1"]}`)
	require.NoError(t, err)
	require.Condition(t, func() bool {
		for _, n := range h.notes {
			if strings.HasPrefix(n, "could not read bat-1: ") && strings.Contains(n, "moov atom not found") {
				return true
			}
		}
		return false
	}, "run log = %q", h.notes)
}
