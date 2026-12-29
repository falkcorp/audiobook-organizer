// file: internal/plugins/maintenance/chapters_provider_test.go
// guid: 3118a907-5efb-45eb-a279-e611e0895526

package maintenance

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"

	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

const cpASIN = "B0GOTHAM99"

// cpLib is a cvStore whose books have an ASIN and no real chapters, with the
// provider and the writes recorded.
type cpLib struct {
	*cvStore
	lists   map[string]*metadata.ChapterList
	failing error

	mu       sync.Mutex
	asked    []string
	refusals map[string]database.ChapterRefusalPayload
	saves    []string
	onFetch  func()
}

func newCPLib() *cpLib {
	return &cpLib{cvStore: newCVStore(), lists: map[string]*metadata.ChapterList{}, refusals: map[string]database.ChapterRefusalPayload{}}
}

// addBook is a 3000 s single-file book with an ASIN whose list has n chapters
// where cvWorker announces them (every 300 s from 100 s) after the credits.
func (l *cpLib) addBook(id string, n int) {
	l.add(id, "The Long Halloween", 0)
	asin := fmt.Sprintf("B0GOTHAM%02d", len(l.books))
	l.books[id].ASIN = &asin
	list := &metadata.ChapterList{ASIN: asin, Region: "us", Accurate: true, RuntimeSec: 3000}
	for i := range n {
		list.Chapters = append(list.Chapters, metadata.ListedChapter{StartSec: 100 + 300*float64(i), Title: fmt.Sprintf("Chapter %d", i+1)})
	}
	l.lists[asin] = list
}

func (l *cpLib) list(id string) *metadata.ChapterList { return l.lists[*l.books[id].ASIN] }

func (l *cpLib) fetch(_ context.Context, asin string) (*metadata.ChapterList, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = append(l.asked, asin)
	if l.onFetch != nil {
		l.onFetch()
	}
	if l.failing != nil {
		return nil, l.failing
	}
	if got := l.lists[asin]; got != nil {
		return got, nil
	}
	return nil, metadata.ErrBadASIN
}

func (l *cpLib) SaveChaptersForBook(id string, chs []database.Chapter) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.saves = append(l.saves, id)
	l.chapters[id] = chs
	return nil
}

func (l *cpLib) RaiseChapterRefusal(p database.ChapterRefusalPayload) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refusals[p.BookID] = p
	return nil
}

func (l *cpLib) ClearChapterRefusal(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.refusals, id)
	return nil
}

func (l *cpLib) ListReviewItems(database.ReviewFilter) ([]database.ReviewItem, int, error) {
	var out []database.ReviewItem
	for _, p := range l.refusals {
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, database.ReviewItem{Payload: string(raw)})
	}
	return out, len(out), nil
}

// cpNarrator hears exactly what is said inside each window, wherever the window
// starts: narration throughout, and chapter i announced at 101 s + 300 s * i after
// three seconds of silence.
func cpNarrator(_ context.Context, jobs map[string]transcribe.PathJob, _ transcribe.BatchOptions) (map[string]transcribe.BatchResult, error) {
	out := map[string]transcribe.BatchResult{}
	for key, j := range jobs {
		from, length := j.Window.Offset, float64(j.Seconds)
		if j.Window.Silence != nil {
			r := transcribe.BatchResult{Silences: []transcribe.Silence{}, ClipSeconds: length}
			for i := range headings {
				start, end := max(98+300*float64(i), from), min(101+300*float64(i), from+length)
				if end-start >= j.Window.Silence.MinSec {
					r.Silences = append(r.Silences, transcribe.Silence{Start: start - from, End: end - from})
				}
			}
			out[key] = r
			continue
		}
		r := transcribe.BatchResult{SegmentsReported: true, ClipSeconds: length, Segments: []transcribe.Segment{}}
		for t := 0.0; t+2 <= length; t++ {
			at := from + t // a whole second or not, as the window starts
			said := "Bruce Wayne watched the city from the rooftop."
			if i := int((at - 100) / 300); at >= 100 && i < len(headings) {
				switch since := at - (101 + 300*float64(i)); {
				case since > -3 && since < 0, since >= 1 && since < 3:
					continue // the pause around a heading
				case since >= 0 && since < 1:
					said = headings[i]
				}
			}
			if n := len(r.Segments); n > 0 && r.Segments[n-1].End > t {
				continue
			}
			r.Segments = append(r.Segments, transcribe.Segment{Start: t, End: t + 2, Text: said})
		}
		out[key] = r
	}
	return out, nil
}

func (l *cpLib) env(w *cvWorker, live bool) chaptersProviderEnv {
	env := chaptersProviderEnv{
		chaptersVerifyEnv: newCVEnv(l.cvStore, cmp.Or(w, &cvWorker{}), &resultReporter{}),
		Fetch:             l.fetch,
		Refused:           func() (map[string]cpRefusal, error) { return earlierChapterRefusals(l) },
		PreflightListen:   func(context.Context) error { return nil },
		Writes:            l,
	}
	// Books are filled side by side, so reads take the lock the writes take.
	env.Chapters = func(id string) ([]database.Chapter, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.chaptersOf(id)
	}
	if w == nil {
		env.Transcribe = cpNarrator
	}
	env.Live = live
	return env
}

func (l *cpLib) run(t *testing.T, w *cvWorker, live bool, p chaptersProviderParams) chaptersProviderResult {
	t.Helper()
	res, err := runChaptersProviderCore(context.Background(), p, l.env(w, live))
	require.NoError(t, err)
	return res
}

// A list as long as the file that the narration announces is stored, from the
// start of the file to its end, with where it came from.
func TestChaptersProvider_StoresACheckedList(t *testing.T) {
	l := newCPLib()
	l.addBook("bk-a", 5)
	res := l.run(t, &cvWorker{}, true, chaptersProviderParams{})
	require.Equal(t, map[string]int{"pass": 1}, res.Outcomes, "%+v", res.Rows)
	require.Equal(t, 1, res.Saved)
	got := l.chapters["bk-a"]
	require.Len(t, got, 5)
	require.Equal(t, database.Chapter{ID: 0, StartSec: 0, EndSec: 400, Title: "Chapter 1", Source: "provider:audnexus"}, got[0])
	require.Equal(t, database.Chapter{ID: 4, StartSec: 1300, EndSec: 3000, Title: "Chapter 5", Source: "provider:audnexus"}, got[4])
	require.Empty(t, l.refusals)

	// A second run leaves it alone and asks nobody.
	l.asked = nil
	res = l.run(t, &cvWorker{}, true, chaptersProviderParams{})
	require.Equal(t, map[string]int{cpSkipHasChapters: 1}, res.Skipped)
	require.Empty(t, l.asked)
}

// A list that is consistently late is stored where the narrator says it.
func TestChaptersProvider_StoresTheShiftedList(t *testing.T) {
	l := newCPLib()
	l.addBook("bk-a", 5)
	for i := range l.list("bk-a").Chapters {
		l.list("bk-a").Chapters[i].StartSec -= 3
	}
	res := l.run(t, nil, true, chaptersProviderParams{})
	require.Equal(t, map[string]int{"shift_suggested": 1}, res.Outcomes, "%+v", res.Rows)
	require.InDelta(t, 401, l.chapters["bk-a"][1].StartSec, 0.01)
	require.Zero(t, l.chapters["bk-a"][0].StartSec)
	require.InDelta(t, 401, l.chapters["bk-a"][0].EndSec, 0.01)
}

// What does not check out is not stored: a list of another length and one the
// narration contradicts are refused with the numbers, and are not looked up again
// until the ASIN changes; a narrator who announces nothing is no refusal.
func TestChaptersProvider_NeverStoresWhatDoesNotCheckOut(t *testing.T) {
	for _, c := range []struct {
		name, outcome, refusal string
		edit                   func(*metadata.ChapterList)
		worker                 *cvWorker
	}{
		{"another edition", "runtime_mismatch", "runtime_mismatch", func(l *metadata.ChapterList) { l.RuntimeSec = 2400 }, &cvWorker{}},
		{"broken list", "invalid_list", "invalid_list", func(l *metadata.ChapterList) { l.Chapters[2].Title = "" }, &cvWorker{}},
		{"boundaries of another cut", "fail", "boundary_match_below_threshold", func(l *metadata.ChapterList) {
			for i := range l.Chapters {
				l.Chapters[i].StartSec -= 12
			}
		}, nil},
		{"nothing announced", "unannounced", "", func(*metadata.ChapterList) {}, &cvWorker{announced: func(string) bool { return false }}},
		{"nothing heard", "incomplete", "", func(*metadata.ChapterList) {}, &cvWorker{silent: func(string) bool { return true }}},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newCPLib()
			l.addBook("bk-a", 5)
			c.edit(l.list("bk-a"))
			res := l.run(t, c.worker, true, chaptersProviderParams{})
			require.Equal(t, map[string]int{c.outcome: 1}, res.Outcomes, "%+v", res.Rows)
			require.Empty(t, l.saves)
			if c.refusal == "" {
				require.Empty(t, l.refusals)
				return
			}
			p := l.refusals["bk-a"]
			require.Equal(t, c.refusal, p.Reason)
			require.Equal(t, "provider:audnexus", p.AttemptedSource)

			l.asked = nil
			require.Equal(t, map[string]int{cpSkipRefused: 1}, l.run(t, c.worker, true, chaptersProviderParams{}).Skipped)
			require.Empty(t, l.asked)
			other := cpASIN
			l.books["bk-a"].ASIN = &other
			require.Equal(t, 1, l.run(t, c.worker, false, chaptersProviderParams{}).Selected, "another ASIN is another list")
		})
	}
}

// A preview reports how each list fits and writes nothing, not even a refusal.
func TestChaptersProvider_PreviewWritesNothing(t *testing.T) {
	l := newCPLib()
	l.addBook("bk-a", 5)
	l.addBook("bk-b", 5)
	l.list("bk-b").RuntimeSec = 2400
	w := &cvWorker{}
	res := l.run(t, w, false, chaptersProviderParams{})
	require.Equal(t, map[string]int{chaptersVerifyPlanned: 1, "runtime_mismatch": 1}, res.Outcomes)
	require.Equal(t, -600.0, res.Rows[1].DiffSec)
	require.Equal(t, 5, res.Windows)
	require.Zero(t, w.calls.Load())
	require.Empty(t, l.saves)
	require.Empty(t, l.refusals)
}

// Which stored sets are kept, and which books are left out.
func TestChaptersProvider_Eligibility(t *testing.T) {
	set := func(src, title string, starts ...float64) []database.Chapter {
		var out []database.Chapter
		for i, s := range starts {
			end := 3000.0
			if i+1 < len(starts) {
				end = starts[i+1]
			}
			out = append(out, database.Chapter{ID: i, StartSec: s, EndSec: end, Title: fmt.Sprintf(title, i+1), Source: src})
		}
		return out
	}
	grid := []float64{0, 600, 1200, 1800, 2400}
	for _, c := range []struct {
		name, skip string
		edit       func(l *cpLib)
	}{
		{"no chapters", "", func(*cpLib) {}},
		{"one chapter", "", func(l *cpLib) { l.chapters["bk-a"] = set("", "The Long Halloween %d", 0) }},
		{"the per-file fallback", "", func(l *cpLib) { l.chapters["bk-a"] = set(chaptersource.Synthesized, "Part %d", 0, 900) }},
		{"markers every ten minutes", "", func(l *cpLib) { l.chapters["bk-a"] = set(chaptersource.Embedded, "Track %d", grid...) }},
		{"real markers", cpSkipHasChapters, func(l *cpLib) { l.chapters["bk-a"] = set(chaptersource.Embedded, "Chapter %d", 0, 500, 1300) }},
		{"markers stored before sources", cpSkipHasChapters, func(l *cpLib) { l.chapters["bk-a"] = set("", "Chapter %d", 0, 500, 1300) }},
		{"a detected set", cpSkipHasChapters, func(l *cpLib) { l.chapters["bk-a"] = set(chaptersource.Detected, "Track %d", grid...) }},
		{"no ASIN", cpSkipNoASIN, func(l *cpLib) { l.books["bk-a"].ASIN = nil }},
		{"a word for an ASIN", cpSkipNoASIN, func(l *cpLib) { w := "Batmobiles"; l.books["bk-a"].ASIN = &w }},
		{"two files", cvSkipMultiFile, func(l *cpLib) { l.files["bk-a"] = append(l.files["bk-a"], l.files["bk-a"][0]) }},
		{"length unknown", cpSkipNoDuration, func(l *cpLib) { l.files["bk-a"][0].Duration = nil }},
		{"held for the owner", cvSkipOwnerManual, func(l *cpLib) {
			l.series = []database.Series{{ID: 7, Name: "Doctor Who"}}
			id := 7
			l.books["bk-a"].SeriesID = &id
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newCPLib()
			l.addBook("bk-a", 5)
			c.edit(l)
			res := l.run(t, &cvWorker{}, false, chaptersProviderParams{})
			if c.skip == "" {
				require.Equal(t, 1, res.Eligible, "%v", res.Skipped)
				return
			}
			require.Equal(t, map[string]int{c.skip: 1}, res.Skipped)
			require.Empty(t, l.asked)
		})
	}
}

// Nothing is locked while a book is looked up and listened to; one that changed
// in the meantime is left as it is.
func TestChaptersProvider_ABookThatChangedIsNotWritten(t *testing.T) {
	for name, change := range map[string]func(l *cpLib){
		"got chapters": func(l *cpLib) {
			l.chapters["bk-a"] = []database.Chapter{{StartSec: 0, EndSec: 900, Title: "One", Source: "embedded"}, {ID: 1, StartSec: 900, EndSec: 3000, Title: "Two", Source: "embedded"}}
		},
		"another file": func(l *cpLib) {
			f := slices.Clone(l.files["bk-a"])
			f[0].FilePath = "/library/gotham/other.m4b"
			l.files["bk-a"] = f
		},
		"retired": func(l *cpLib) { yes := true; b := *l.books["bk-a"]; b.MarkedForDeletion = &yes; l.books["bk-a"] = &b },
	} {
		t.Run(name, func(t *testing.T) {
			l := newCPLib()
			l.addBook("bk-a", 5)
			l.onFetch = func() { change(l) }
			res := l.run(t, &cvWorker{}, true, chaptersProviderParams{})
			require.Equal(t, map[string]int{cpChanged: 1}, res.Outcomes, "%+v", res.Rows)
			require.Empty(t, l.saves)
		})
	}
}

// limit takes the first books by id, after goes on behind them, and a run cut off
// by a restart works through the books it had chosen.
func TestChaptersProvider_CohortIsStable(t *testing.T) {
	l := newCPLib()
	for _, id := range []string{"bk-a", "bk-b", "bk-c"} {
		l.addBook(id, 5)
	}
	env := l.env(&cvWorker{}, true)
	var saved chaptersProviderState
	env.SaveCheckpoint = func(v any) error { saved = v.(chaptersProviderState); return nil }
	res, err := runChaptersProviderCore(context.Background(), chaptersProviderParams{Limit: 2}, env)
	require.NoError(t, err)
	require.Equal(t, "bk-b", res.LastBookID)
	require.Equal(t, []string{"bk-a", "bk-b"}, saved.BookIDs)

	resumed := l.env(&cvWorker{}, true)
	resumed.Cohort = saved.BookIDs
	res, err = runChaptersProviderCore(context.Background(), chaptersProviderParams{Limit: 2}, resumed)
	require.NoError(t, err)
	require.Zero(t, res.Selected, "both were filled; bk-c is not taken in their place")

	res = l.run(t, &cvWorker{}, true, chaptersProviderParams{Limit: 2, After: "bk-b"})
	require.Equal(t, "bk-c", res.LastBookID)
	require.Equal(t, 1, res.Saved)
}

// A provider that does not answer is reported as a failed run, and one that is
// switched off ends the run at once.
func TestChaptersProvider_ProviderDown(t *testing.T) {
	l := newCPLib()
	l.addBook("bk-a", 5)
	l.failing = errors.New("bad gateway")
	res, err := runChaptersProviderCore(context.Background(), chaptersProviderParams{}, l.env(&cvWorker{}, true))
	require.ErrorContains(t, err, "try again later")
	require.Equal(t, map[string]int{cpFetchFailed: 1}, res.Outcomes)
	require.Empty(t, l.refusals)

	l.failing = metadata.ErrNoProvider
	_, err = runChaptersProviderCore(context.Background(), chaptersProviderParams{}, l.env(&cvWorker{}, true))
	require.ErrorIs(t, err, metadata.ErrNoProvider)
}

// The undo removes what this job stored and nothing else.
func TestChaptersProvider_Remove(t *testing.T) {
	l := newCPLib()
	l.addBook("bk-a", 5)
	l.run(t, &cvWorker{}, true, chaptersProviderParams{})
	l.add("bk-b", "The Killing Joke", 3)
	ids := []string{"bk-a", "bk-b"}

	res := l.run(t, &cvWorker{}, false, chaptersProviderParams{BookIDs: ids, Remove: true})
	require.Equal(t, map[string]int{cpRemoved: 1}, res.Outcomes)
	require.Len(t, l.chapters["bk-a"], 5, "a preview removes nothing")

	res = l.run(t, &cvWorker{}, true, chaptersProviderParams{BookIDs: ids, Remove: true})
	require.Equal(t, map[string]int{cpSkipNotProvider: 1}, res.Skipped)
	require.Empty(t, l.chapters["bk-a"])
	require.Len(t, l.chapters["bk-b"], 3)
}

func TestChaptersProvider_RefusesBadParams(t *testing.T) {
	l := newCPLib()
	for _, p := range []chaptersProviderParams{
		{Limit: -1}, {Limit: chaptersProviderMaxLimit + 1}, {Limit: 3, BookIDs: []string{"bk-a"}},
		{After: "bk-a", BookIDs: []string{"bk-a"}}, {ToleranceSec: 31}, {ToleranceSec: -1}, {Remove: true}, {Remove: true, Detect: true, BookIDs: []string{"bk-a"}},
	} {
		_, err := runChaptersProviderCore(context.Background(), p, l.env(&cvWorker{}, false))
		require.Error(t, err, "%+v", p)
	}
	require.Zero(t, l.listed.Load())
}

// The writes go through the gate the kind's own Effects admit, live only, and a
// refusal written that way is read back as one of this provider's.
func TestChaptersProvider_WritesAreGated(t *testing.T) {
	s, id := g2Fixture(t)
	def := chaptersProviderNative(s, newT6G4Deps(s, g4HostSpy{root: t.TempDir()}, ""), nil)
	env := chaptersProviderEnv{}
	env.Live = true
	row := chaptersProviderRow{ASIN: cpASIN, DiffSec: -600}
	row.BookID, row.Outcome = id, "runtime_mismatch"
	chs := []database.Chapter{{StartSec: 0, EndSec: 900, Title: "One", Source: cpSource}, {ID: 1, StartSec: 900, EndSec: 3000, Title: "Two", Source: cpSource}}

	fence := writertest.New(def, tasks.ModeLive)
	env.Writes = gatedChaptersProviderWrites{gate: newBooksGate(fence, writer.SharedRows()), src: s}
	require.NoError(t, env.refuse(row, cpSource))
	got, err := earlierChapterRefusals(s)
	require.NoError(t, err)
	require.Equal(t, map[string]cpRefusal{id: {ASIN: cpASIN}}, got)
	require.NoError(t, env.Writes.SaveChaptersForBook(id, chs))
	require.NoError(t, env.Writes.ClearChapterRefusal(id))
	got, err = earlierChapterRefusals(s)
	require.NoError(t, err)
	require.Empty(t, got)
	stored, err := s.GetChaptersForBook(id)
	require.NoError(t, err)
	require.Equal(t, chs, stored)
	require.NoError(t, fence.RequireClean())
	require.Len(t, fence.Writes(), 3)

	preview := gatedChaptersProviderWrites{gate: newBooksGate(nil, writer.SharedRows()), src: s}
	require.ErrorIs(t, preview.SaveChaptersForBook(id, nil), tasks.ErrOutsideEffects)
	require.ErrorIs(t, preview.RaiseChapterRefusal(database.ChapterRefusalPayload{BookID: id, AttemptedSource: cpSource}), tasks.ErrOutsideEffects)
}
