// file: internal/server/candidate_ladder_test.go
// guid: 3d8a1c52-6e97-4f0b-8a24-9c7e5b1d0f68

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// A credit announcement the classifier parses with a narrator (confidence
// 0.95), so the heard title is trusted as the primary query.
const ladderIntroText = "The Long Halloween written by Harvey Dent, read by Alfred Pennyworth."

// askLog records every provider ask in order as "<provider>:<title>".
type askLog struct {
	mu  sync.Mutex
	seq []string
}

func (l *askLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq = append(l.seq, s)
}

func (l *askLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.seq)
}

func (l *askLog) titlesOf(provider string) []string {
	var out []string
	for _, s := range l.all() {
		if p, title, ok := strings.Cut(s, ":"); ok && p == provider && (len(out) == 0 || out[len(out)-1] != title) {
			// Consecutive repeats are one ask: a provider is asked a title
			// with and without the author, which the fakes log separately.
			out = append(out, title)
		}
	}
	return out
}

// recordAsks makes every fake provider log its asks; audibleAnswers maps a
// queried title to the title Audible answers it with (absent: nothing).
func recordAsks(f *fallbackFixture, audibleAnswers map[string]string) *askLog {
	l := &askLog{}
	f.audible.answer = func(q string) []metadata.BookMetadata {
		l.add("Audible:" + q)
		if t, ok := audibleAnswers[q]; ok {
			return answersTitle(t, "Lucius Fox")(q)
		}
		return nil
	}
	f.openlib.answer = func(q string) []metadata.BookMetadata { l.add("Open Library:" + q); return nil }
	f.google.answer = func(q string) []metadata.BookMetadata { l.add("Google Books:" + q); return nil }
	return l
}

// ladderBook is a book titled "Year One" whose files sit in a folder named
// "Batman Year One" and are called "Hush Opening", with a trusted transcript
// naming "The Long Halloween": all four rungs.
func (f *fallbackFixture) ladderBook(t *testing.T, mutate ...func(*database.Book)) *database.Book {
	t.Helper()
	return f.book(t, "Year One", append([]func(*database.Book){func(b *database.Book) {
		b.FilePath = "/lib/Lucius Fox/Batman Year One/Hush Opening.m4b"
		b.TranscribedTitle = new("The Long Halloween")
		b.TranscribedAuthor = new("Harvey Dent")
		b.IntroTranscription = new(ladderIntroText)
	}}, mutate...)...)
}

func (f *fallbackFixture) fetchOnce(ctx context.Context, t *testing.T, bookID string) CandidateResult {
	t.Helper()
	return f.s.fetchCandidateForBook(ctx, f.mfs, f.s.storeForWiring(), rate.NewLimiter(rate.Inf, 1), "op-ladder", bookID, false, false,
		metabatch.NewFolderMemo(f.s.storeForWiring()), false)
}

// hasRungStamp reports whether the stand-in source was answered on e, under
// whatever title it was asked with.
func hasRungStamp(e *database.MetadataCandidateCache, source string) bool {
	for k := range e.RungAttempts {
		if k == source || strings.HasPrefix(k, metafetch.RungKey(source, "")) {
			return true
		}
	}
	return false
}

func candidatesOf(t *testing.T, e *database.MetadataCandidateCache) []metafetch.MetadataCandidate {
	t.Helper()
	require.NotNil(t, e)
	var out []metafetch.MetadataCandidate
	for _, raw := range e.Candidates {
		var c metafetch.MetadataCandidate
		require.NoError(t, json.Unmarshal(raw, &c))
		out = append(out, c)
	}
	return out
}

// The own-title rung finds the book after the transcript rung found nothing:
// the candidate is recorded with the stand-in that found it, and the row stays
// identified by the PRIMARY question (so the next tick's verdict and the apply
// identity read it).
func TestLadder_LaterRungFindsAndRowIdentityIsThePrimary(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := recordAsks(f, map[string]string{"Year One": "Year One"})
	b := f.ladderBook(t)

	r := f.fetchOnce(context.Background(), t, b.ID)
	require.Equal(t, "matched", r.Status, r.Error)
	assert.Equal(t, "The Long Halloween", r.SearchQuery, "the result names the primary question")
	assert.Equal(t, metabatch.SearchQuerySourceTranscribedTitle, r.SearchQuerySource)
	// The own-title rung found a book it asked for, but the gate refuses that
	// candidate (the book's own transcription names another work), so it
	// satisfies nothing and the folder and the file stem are asked too.
	assert.Equal(t, []string{"The Long Halloween", "Year One", "Batman Year One", "Hush Opening"}, asks.titlesOf("Audible"))

	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	cands := candidatesOf(t, entry)
	require.Len(t, cands, 1)
	assert.Equal(t, metabatch.SearchQuerySourceTitle, cands[0].SearchQuerySource, "the candidate says which stand-in found it")
	assert.Equal(t, "Year One", cands[0].SearchQuery)
	assert.False(t, cands[0].TranscriptDisagrees)
	assert.Contains(t, entry.RungAttempts, metafetch.RungKey(metabatch.SearchQuerySourceTitle, "Year One"))

	// The row's identity is the primary question: the batch verdict a later
	// tick asks, and the apply identity check, both read it as the book's.
	got, verdict, _ := f.mfs.CachedBatchVerdict(b, "The Long Halloween", "")
	assert.Equal(t, metafetch.BatchVerdictFreshCandidates, verdict)
	assert.NotNil(t, got)
	assert.True(t, f.mfs.CachedQueryMatchesIdentity(entry, b, nil, "The Long Halloween"))
	assert.False(t, f.mfs.CachedQueryMatchesIdentity(entry, b, nil, "Year One"),
		"hashed under the own title it would be the pre-change row, not this one")
}

// A primary that holds candidates, then a later rung that comes back empty:
// the candidates are kept (PR B's rename fix covers Stale rows only; this is a
// different hash, a non-Stale row and an empty answer). The whole ladder runs
// before any fallback provider: Open Library, then Google Books, once each,
// asked the primary rung's question.
func TestLadder_EmptyLaterRungKeepsPrimaryCandidatesAndFallbackWaitsForTheLadder(t *testing.T) {
	f := newFallbackFixture(t, 800)
	// The primary answers a book that is not this one: a candidate the
	// stored title refuses, so the ladder must go on.
	asks := recordAsks(f, map[string]string{"The Long Halloween": "Dark Victory"})
	b := f.ladderBook(t)

	r := f.fetchOnce(context.Background(), t, b.ID)
	assert.NotEqual(t, "error", r.Status, r.Error)

	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	cands := candidatesOf(t, entry)
	require.Len(t, cands, 1, "the empty rungs did not wipe the primary's candidate")
	assert.Equal(t, "Dark Victory", cands[0].Title)
	assert.Equal(t, metabatch.SearchQuerySourceTranscribedTitle, cands[0].SearchQuerySource)

	assert.Equal(t, []string{"The Long Halloween", "Year One", "Batman Year One", "Hush Opening"}, asks.titlesOf("Audible"))
	for _, src := range []string{metabatch.SearchQuerySourceTitle, metabatch.SearchQuerySourceFolderTitle, metabatch.SearchQuerySourceFileStem} {
		assert.True(t, hasRungStamp(entry, src), "every rung asked is stamped: %s", src)
	}
	// Order: every Audible ask, then Open Library, then Google; both fallback
	// providers are asked the PRIMARY rung's question, once each.
	all := asks.all()
	lastAudible, firstOL, firstGoogle := -1, -1, -1
	for i, s := range all {
		switch {
		case strings.HasPrefix(s, "Audible:"):
			lastAudible = i
		case strings.HasPrefix(s, "Open Library:") && firstOL < 0:
			firstOL = i
		case strings.HasPrefix(s, "Google Books:") && firstGoogle < 0:
			firstGoogle = i
		}
	}
	require.True(t, firstOL > lastAudible && firstGoogle > firstOL, "order = %v", all)
	assert.Equal(t, []string{"The Long Halloween"}, asks.titlesOf("Open Library"))
	assert.Equal(t, []string{"The Long Halloween"}, asks.titlesOf("Google Books"))
}

// A ladder cut short never reaches Google Books, and the next run resumes at
// the next rung: the answered ones are stamped and not asked again.
func TestLadder_CancelMidLadderResumesAndNeverSpendsGoogle(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := recordAsks(f, nil)
	b := f.ladderBook(t)

	ctx, cancel := context.WithCancel(context.Background())
	f.audible.answer = func(q string) []metadata.BookMetadata {
		asks.add("Audible:" + q)
		if q == "Year One" {
			cancel() // the run is cut while the second rung is in flight
		}
		return nil
	}
	r := f.fetchOnce(ctx, t, b.ID)
	assert.Equal(t, "error", r.Status, "a cut ladder is not a no_match")
	assert.Zero(t, f.google.calls.Load(), "Google Books is never asked on an unfinished ladder")
	assert.Zero(t, f.openlib.calls.Load(), "nor Open Library")

	// The second run resumes: the transcript rung is not asked again.
	f.audible.answer = func(q string) []metadata.BookMetadata { asks.add("Audible:" + q); return nil }
	f.resetCalls()
	asks2 := len(asks.all())
	r = f.fetchOnce(context.Background(), t, b.ID)
	assert.NotEqual(t, "error", r.Status, r.Error)
	resumed := asks.all()[asks2:]
	assert.NotContains(t, resumed, "Audible:The Long Halloween", "the answered primary is not asked again")
	assert.Contains(t, resumed, "Audible:Year One")
	assert.Contains(t, resumed, "Audible:Hush Opening")
}

// A book whose ladder is complete may reach Google Books; one whose ladder is
// not is held out of the selection's Google funding.
func TestLadder_SelectionHoldsGoogleUntilTheLadderIsAsked(t *testing.T) {
	f := newFallbackFixture(t, 800)
	recordAsks(f, nil)
	b := f.ladderBook(t)

	ctx, cancel := context.WithCancel(context.Background())
	f.audible.answer = func(q string) []metadata.BookMetadata {
		if q == "Year One" {
			cancel()
		}
		return nil
	}
	f.fetchOnce(ctx, t, b.ID) // primary answered empty and written; ladder cut after it

	sel, err := unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, metabatch.NewFolderMemo(f.store), nil, 800)
	require.NoError(t, err)
	assert.Contains(t, sel.IDs, b.ID, "an unasked ladder is selected")
	assert.Equal(t, 1, sel.GoogleLadderPending)
	assert.Contains(t, sel.GoogleCapped, b.ID, "its Google step is put off, not funded")

	// Run it to the end; the book then waits on nothing but the fallback
	// providers it was asked, and the ladder is not selected again.
	f.audible.answer = func(string) []metadata.BookMetadata { return nil }
	f.fetchOnce(context.Background(), t, b.ID)
	sel, err = unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, metabatch.NewFolderMemo(f.store), nil, 800)
	require.NoError(t, err)
	assert.Zero(t, sel.LadderPending+sel.GoogleLadderPending, "a finished ladder is not asked again")
}

// The per-tick cap selects exactly N books whose primary changed, in id order,
// and counts the rest as deferred; 0 means no cap; the flag off restores the
// own-title primary and selects none of them.
func TestLadder_ReaskCapSelectsExactlyNAndFlagOffSelectsNone(t *testing.T) {
	f := newFallbackFixture(t, 800)
	recordAsks(f, nil)
	var ids []string
	for i := range 5 {
		b := f.ladderBook(t, func(b *database.Book) { b.Title = fmt.Sprintf("Year %d", i+1) })
		// An empty row answered the OLD primary's question (the own title).
		require.NoError(t, f.store.PutMetadataCache(&database.MetadataCandidateCache{BookID: b.ID,
			SourceHash: "old", SearchFingerprint: metafetch.FingerprintPrefix + "0000"}))
		ids = append(ids, b.ID)
	}
	sort := func() ([]string, unfetchedSelection) {
		sel, err := unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, metabatch.NewFolderMemo(f.store), nil, 800)
		require.NoError(t, err)
		return sel.IDs, sel
	}

	require.NoError(t, f.store.SetSetting(metabatch.SettingTranscriptReaskPerTick, "2", "string"))
	got, sel := sort()
	assert.Len(t, got, 2, "the cap is exact")
	assert.Equal(t, 2, sel.ReaskPrimaryChanged)
	assert.Equal(t, 3, sel.ReaskDeferred)
	want := slices.Clone(ids)
	slices.Sort(want)
	assert.Equal(t, want[:2], got, "the lowest ids go first, deterministically")

	require.NoError(t, f.store.SetSetting(metabatch.SettingTranscriptReaskPerTick, "0", "string"))
	got, _ = sort()
	assert.Len(t, got, 5, "0 is no cap")

	require.NoError(t, f.store.SetSetting(metabatch.SettingTranscriptFirstSearch, "off", "string"))
	got, sel = sort()
	assert.Zero(t, sel.ReaskPrimaryChanged+sel.ReaskDeferred, "the rollback flag turns the whole re-ask off")
	_ = got
}

// A row with candidates, none usable, whose primary query changed to a
// transcript is selected: before 2026-11-29 it waited for a stale-refetch it
// did not qualify for.
func TestLadder_DeferredNonEmptyUnusableRowIsSelected(t *testing.T) {
	f := newFallbackFixture(t, 800)
	recordAsks(f, nil)
	b := f.ladderBook(t)
	blob, err := json.Marshal(metafetch.MetadataCandidate{Title: "Dark Victory", Author: "Harvey Dent", Source: "Audible"})
	require.NoError(t, err)
	require.NoError(t, f.store.PutMetadataCache(&database.MetadataCandidateCache{BookID: b.ID, SourceHash: "old",
		SearchFingerprint: metafetch.FingerprintPrefix + "0000", Candidates: []json.RawMessage{blob}}))

	sel, err := unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, metabatch.NewFolderMemo(f.store), nil, 800)
	require.NoError(t, err)
	assert.Equal(t, []string{b.ID}, sel.IDs)
	assert.Equal(t, 1, sel.ReaskPrimaryChanged)

	// A book whose own title IS the transcript, holding a USABLE candidate on
	// its old row, is not re-asked: the answer it has is a good one.
	same := f.ladderBook(t, func(b *database.Book) {
		b.Title = "The Long Halloween"
		b.FilePath = "/lib/Harvey Dent/The Long Halloween/book.m4b"
	})
	good, err := json.Marshal(metafetch.MetadataCandidate{Title: "The Long Halloween", Author: "Harvey Dent", Source: "Audible", Narrator: "N. Reader", Score: 0.95})
	require.NoError(t, err)
	require.NoError(t, f.store.PutMetadataCache(&database.MetadataCandidateCache{BookID: same.ID, SourceHash: "old",
		SearchFingerprint: metafetch.FingerprintPrefix + "0000", Candidates: []json.RawMessage{good}}))
	sel, err = unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, metabatch.NewFolderMemo(f.store), nil, 800)
	require.NoError(t, err)
	assert.NotContains(t, sel.IDs, same.ID)
}

// A misfiled transcript (it names another work than the book's own title)
// marks its candidates, and the row stays review-only.
func TestLadder_MisfiledTranscriptMarksItsCandidates(t *testing.T) {
	f := newFallbackFixture(t, 800)
	recordAsks(f, map[string]string{"The Long Halloween": "The Long Halloween"})
	b := f.ladderBook(t)

	f.fetchOnce(context.Background(), t, b.ID)
	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	cands := candidatesOf(t, entry)
	require.NotEmpty(t, cands)
	assert.True(t, cands[0].TranscriptDisagrees, "the transcript names another work than the title 'Year One'")
	assert.Equal(t, metabatch.SearchQuerySourceTranscribedTitle, cands[0].SearchQuerySource)
}

// A hit the misfiled transcript found settles nothing: it is review-only and
// names a different work than the book's title, so the own-title rung (and the
// ones after it) still get their turn. Stopping on it would never ask Audible
// for the book the title names.
func TestLadder_MisfiledTranscriptHitDoesNotEndTheLadder(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := recordAsks(f, map[string]string{"The Long Halloween": "The Long Halloween"})
	b := f.ladderBook(t)

	f.fetchOnce(context.Background(), t, b.ID)
	assert.Equal(t, []string{"The Long Halloween", "Year One", "Batman Year One", "Hush Opening"}, asks.titlesOf("Audible"),
		"every rung is asked: the misfiled transcript's hit does not satisfy the ladder")
	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	for _, src := range []string{metabatch.SearchQuerySourceTitle, metabatch.SearchQuerySourceFolderTitle, metabatch.SearchQuerySourceFileStem} {
		assert.True(t, hasRungStamp(entry, src), "every rung is stamped: %s", src)
	}
}

// A candidate that agrees with the rung that found it but that the apply gate
// refuses (an ASIN that contradicts the book's own) satisfies nothing: the
// remaining rungs are asked, and Google Books is never reached before the whole
// ladder is stamped.
func TestLadder_AgreeingButRefusedHitDoesNotEndTheLadder(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := &askLog{}
	f.audible.answer = func(q string) []metadata.BookMetadata {
		asks.add("Audible:" + q)
		if q == "The Long Halloween" {
			return []metadata.BookMetadata{{Title: "The Long Halloween", Author: "Lucius Fox", Narrator: "N. Reader", ASIN: "B0CONFLICT1"}}
		}
		return nil
	}
	f.openlib.answer = func(q string) []metadata.BookMetadata { asks.add("Open Library:" + q); return nil }
	f.google.answer = func(q string) []metadata.BookMetadata { asks.add("Google Books:" + q); return nil }
	b := f.ladderBook(t, func(b *database.Book) {
		b.Title = "The Long Halloween"
		b.ASIN = new("B0BOOKASIN1")
	})

	f.fetchOnce(context.Background(), t, b.ID)
	all := asks.all()
	lastAudible, firstGoogle := -1, -1
	for i, s := range all {
		switch {
		case strings.HasPrefix(s, "Audible:"):
			lastAudible = i
		case strings.HasPrefix(s, "Google Books:") && firstGoogle < 0:
			firstGoogle = i
		}
	}
	assert.Equal(t, []string{"The Long Halloween", "Batman Year One", "Hush Opening"}, asks.titlesOf("Audible"),
		"the refused hit satisfied nothing: every rung is asked")
	require.True(t, firstGoogle > lastAudible, "Google Books only after every rung: %v", all)
	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	for _, src := range []string{metabatch.SearchQuerySourceFolderTitle, metabatch.SearchQuerySourceFileStem} {
		assert.True(t, hasRungStamp(entry, src), src)
	}
}

// The ladder does stop when a rung finds a candidate the gate accepts that is
// the book the rung asked for: a book whose transcript is not trusted starts at
// its own title, which finds it, so the folder and file stem are not asked and
// the row is complete (no Google Books).
func TestLadder_UsableAgreeingHitStopsTheLadder(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := recordAsks(f, map[string]string{"Year One": "Year One"})
	b := f.ladderBook(t, func(b *database.Book) {
		b.TranscribedTitle, b.TranscribedAuthor, b.IntroTranscription = nil, nil, nil
	})

	r := f.fetchOnce(context.Background(), t, b.ID)
	require.Equal(t, "matched", r.Status, r.Error)
	assert.Equal(t, []string{"Year One"}, asks.titlesOf("Audible"), "the own title found the book: nothing after it is asked")
	assert.Zero(t, f.google.calls.Load())
}

// The transcription auto-match reads the candidate the transcription names,
// wherever the merged row holds it, instead of slot 0; the apply names the same
// one from the title the op gated on. A row with no title match keeps slot 0.
func TestTranscriptionCandidateSlot_PicksTheTranscribedTitleNotSlotZero(t *testing.T) {
	mk := func(title string) json.RawMessage {
		b, err := json.Marshal(metafetch.MetadataCandidate{Title: title, Source: "Audible"})
		require.NoError(t, err)
		return b
	}
	entry := &metafetch.MetadataCandidateCache{Candidates: []json.RawMessage{mk("Dark Victory"), mk("The Long Halloween"), mk("Hush")}}
	assert.Equal(t, 1, transcriptionCandidateSlot(entry, "the long halloween", ""))
	assert.Equal(t, 0, transcriptionCandidateSlot(entry, "Knightfall", ""), "no match keeps slot 0 and the op's title gate refuses it")
	assert.Equal(t, 0, transcriptionCandidateSlot(entry, "", ""), "no transcribed title keeps slot 0")
}

func TestSearchTranscriptionCandidate_ReadsTheMatchingSlotOfAMergedRow(t *testing.T) {
	f := newFallbackFixture(t, 800)
	b := f.book(t, "", func(b *database.Book) {
		b.FilePath = "/lib/Harvey Dent/Unknown/book.m4b"
		b.TranscribedTitle = new("The Long Halloween")
		b.TranscribedAuthor = new("Harvey Dent")
	})
	mk := func(title string) json.RawMessage {
		blob, err := json.Marshal(metafetch.MetadataCandidate{Title: title, Author: "Harvey Dent", Source: "Audible", Narrator: "N. Reader", Score: 0.95})
		require.NoError(t, err)
		return blob
	}
	require.NoError(t, f.store.PutMetadataCache(&database.MetadataCandidateCache{BookID: b.ID,
		SourceHash:        metafetch.BatchSourceHash(b.ID, "The Long Halloween", ""),
		Candidates:        []json.RawMessage{mk("Dark Victory"), mk("The Long Halloween")},
		FetchedAt:         time.Now().UTC(),
		SearchFingerprint: metafetch.FingerprintPrefix + "0000"}))

	top, found, err := f.s.SearchTranscriptionCandidate(context.Background(), b.ID, "The Long Halloween", "Harvey Dent")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "The Long Halloween", top.Title, "slot 1, the candidate the transcription names, not slot 0")
}

// Two editions share the transcribed title: the one whose author the op's gate
// accepts is offered, and the apply half, which passes that candidate's own
// author, lands on the same one.
func TestTranscriptionCandidateSlot_PrefersTheEditionWithTheAuthor(t *testing.T) {
	mk := func(author string) json.RawMessage {
		b, err := json.Marshal(metafetch.MetadataCandidate{Title: "The Long Halloween", Author: author, Source: "Audible"})
		require.NoError(t, err)
		return b
	}
	entry := &metafetch.MetadataCandidateCache{Candidates: []json.RawMessage{
		mk("Lucius Fox"), mk("Harvey Dent, Selina Kyle"), mk("Harvey Dent")}}
	assert.Equal(t, 2, transcriptionCandidateSlot(entry, "The Long Halloween", "Harvey Dent"), "the exact author first")
	assert.Equal(t, 1, transcriptionCandidateSlot(entry, "The Long Halloween", "harvey dent"), "else the first the gate accepts")
	assert.Equal(t, 1, transcriptionCandidateSlot(entry, "The Long Halloween", "Harvey Dent, Selina Kyle"), "the apply half finds that one again")
	assert.Equal(t, 0, transcriptionCandidateSlot(entry, "The Long Halloween", "Bruce Wayne"), "nobody agrees: the first, which the gate refuses")
	assert.Equal(t, 0, transcriptionCandidateSlot(entry, "The Long Halloween", ""), "no author heard: the first")
}

// A stand-in a chain source failed waits its backoff: the book is neither
// selected nor asked again before then, no fallback provider is asked in the
// meantime, and once the wait is over the ladder resumes at that stand-in.
func TestLadder_FailedRungWaitsItsBackoff(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := recordAsks(f, nil)
	flaky := &flakySource{failOn: "Year One"}
	f.mfs.SetOverrideSources([]metadata.MetadataSource{f.audible, flaky, f.openlib, f.google})
	b := f.ladderBook(t)
	at := func(d time.Duration) {
		t.Cleanup(metafetch.SetClockForTesting(func() time.Time { return f.clock.Add(d) }))
	}
	sel := func() unfetchedSelection {
		t.Helper()
		s, err := unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, metabatch.NewFolderMemo(f.store), nil, 800)
		require.NoError(t, err)
		return s
	}

	at(0)
	require.Equal(t, "error", f.fetchOnce(context.Background(), t, b.ID).Status)

	at(time.Hour)
	s := sel()
	assert.NotContains(t, s.IDs, b.ID, "selected while its failed rung waits")
	assert.Equal(t, 1, s.LadderWaiting)
	before := len(asks.all())
	r := f.fetchOnce(context.Background(), t, b.ID)
	assert.Equal(t, candidateStatusDeferred, r.Status, r.Error)
	assert.Len(t, asks.all(), before, "a waiting ladder asks nobody, Open Library and Google Books included")

	flaky.setFailOn("")
	at(database.OwedBackoff[0] + time.Hour)
	s = sel()
	assert.Contains(t, s.IDs, b.ID)
	assert.Zero(t, s.LadderWaiting)
	f.fetchOnce(context.Background(), t, b.ID)
	assert.Contains(t, asks.all()[before:], "Audible:Year One")
	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	assert.Empty(t, entry.RungOwed, "the answer clears the debt")
}

// An owner's forced fetch asks a waiting stand-in at once.
func TestLadder_ForceIgnoresTheRungBackoff(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := recordAsks(f, nil)
	flaky := &flakySource{failOn: "Year One"}
	f.mfs.SetOverrideSources([]metadata.MetadataSource{f.audible, flaky, f.openlib, f.google})
	b := f.ladderBook(t)
	f.fetchOnce(context.Background(), t, b.ID)
	flaky.setFailOn("")
	before := len(asks.all())
	f.s.fetchCandidateForBook(context.Background(), f.mfs, f.s.storeForWiring(), rate.NewLimiter(rate.Inf, 1), "op-force", b.ID, true, false,
		metabatch.NewFolderMemo(f.s.storeForWiring()), false)
	assert.Contains(t, asks.all()[before:], "Audible:Year One")
}

// A renamed work folder is another question: it is asked under its new name
// without waiting for the old name's answer to age out.
func TestLadder_RenamedFolderIsAskedUnderItsNewName(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := recordAsks(f, nil)
	b := f.ladderBook(t)
	f.fetchOnce(context.Background(), t, b.ID)
	b, err := f.store.GetBookByID(b.ID)
	require.NoError(t, err)
	b.FilePath = "/lib/Lucius Fox/Dark Victory/Hush Opening.m4b"
	_, err = f.store.UpdateBook(b.ID, b)
	require.NoError(t, err)

	sel, err := unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, metabatch.NewFolderMemo(f.store), nil, 800)
	require.NoError(t, err)
	assert.Contains(t, sel.IDs, b.ID)
	before := len(asks.all())
	f.fetchOnce(context.Background(), t, b.ID)
	resumed := asks.all()[before:]
	assert.Contains(t, resumed, "Audible:Dark Victory")
	assert.NotContains(t, resumed, "Audible:Hush Opening", "the unchanged file name keeps its answer")
}

// A row hashed under another form of the author's credit is still the book's,
// so a later rung that finds something merges into it. The rung's own hash
// differs from the row's; only CarryFrom keeps the earlier candidate.
func TestLadder_RungMergesIntoARowUnderAnotherAuthorForm(t *testing.T) {
	const raw = "zzHarvey Dent"
	f := newFallbackFixture(t, 800)
	recordAsks(f, map[string]string{"The Long Halloween": "The Long Halloween"})
	a, err := f.store.CreateAuthor(raw)
	require.NoError(t, err)
	b := f.ladderBook(t, func(b *database.Book) { b.AuthorID = &a.ID })
	ctx, cancel := context.WithCancel(context.Background())
	first := f.audible.answer
	f.audible.answer = func(q string) []metadata.BookMetadata {
		if q == "Year One" {
			cancel()
			return nil
		}
		return first(q)
	}
	f.fetchOnce(ctx, t, b.ID)
	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	require.Len(t, candidatesOf(t, entry), 1)
	old := metafetch.BatchSourceHash(b.ID, "The Long Halloween", raw)
	require.NotEqual(t, old, entry.SourceHash, "fixture: the fetch hashes the cleaned credit")
	entry.SourceHash = old
	require.NoError(t, f.store.PutMetadataCache(entry))

	recordAsks(f, map[string]string{"The Long Halloween": "The Long Halloween", "Year One": "Year One"})
	f.fetchOnce(context.Background(), t, b.ID)
	entry, err = f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	var titles []string
	for _, c := range candidatesOf(t, entry) {
		titles = append(titles, c.Title)
	}
	assert.Contains(t, titles, "Year One", "fixture: the rung answered with results")
	assert.Contains(t, titles, "The Long Halloween", "the rung replaced the row instead of merging into it")
}
