// file: internal/plugins/maintenance/chapters_verify_test.go
// version: 1.0.1
// guid: 9d4b7e20-3a15-4c68-b0f9-6e2a8c1d5f37
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chapterverify"
	"github.com/falkcorp/audiobook-organizer/internal/franchise"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/stretchr/testify/require"
)

// cvStore is the library the op reads: a few books, each with its file rows and
// stored chapters, and the franchise tags of the owner-manual guard.
type cvStore struct {
	books    map[string]*database.Book
	files    map[string][]database.BookFile
	chapters map[string][]database.Chapter
	tags     map[string][]database.BookTag
	series   []database.Series

	listed atomic.Int32
}

func newCVStore() *cvStore {
	return &cvStore{
		books: map[string]*database.Book{}, files: map[string][]database.BookFile{},
		chapters: map[string][]database.Chapter{}, tags: map[string][]database.BookTag{},
	}
}

func (s *cvStore) ListBookIDs() ([]string, error) {
	s.listed.Add(1)
	ids := make([]string, 0, len(s.books))
	for id := range s.books {
		ids = append(ids, id)
	}
	return ids, nil
}
func (s *cvStore) GetAllSeries() ([]database.Series, error)      { return s.series, nil }
func (s *cvStore) GetBookByID(id string) (*database.Book, error) { return s.books[id], nil }
func (s *cvStore) GetBookFiles(id string) ([]database.BookFile, error) {
	return s.files[id], nil
}
func (s *cvStore) GetBookAuthors(string) ([]database.BookAuthor, error)     { return nil, nil }
func (s *cvStore) GetAuthorByID(int) (*database.Author, error)              { return nil, nil }
func (s *cvStore) GetBookNarrators(string) ([]database.BookNarrator, error) { return nil, nil }
func (s *cvStore) GetNarratorByID(int) (*database.Narrator, error)          { return nil, nil }
func (s *cvStore) GetBookTagsDetailed(id string) ([]database.BookTag, error) {
	return s.tags[id], nil
}
func (s *cvStore) chaptersOf(id string) ([]database.Chapter, error) { return s.chapters[id], nil }

// add stores a single-file book with n chapters on a 300 s grid from 100 s,
// the file 3000 s long.
func (s *cvStore) add(id, title string, n int) {
	dur := 3000
	s.books[id] = &database.Book{ID: id, Title: title, FilePath: "/library/gotham/" + id + ".m4b"}
	s.files[id] = []database.BookFile{{ID: id + "-f", BookID: id, FilePath: "/library/gotham/" + id + ".m4b", Duration: &dur}}
	chs := make([]database.Chapter, n)
	for i := range chs {
		chs[i] = database.Chapter{ID: i, StartSec: 100 + 300*float64(i), EndSec: 100 + 300*float64(i+1), Title: "The Long Halloween"}
	}
	s.chapters[id] = chs
}

// headings is what the narrator says at chapter i of a book (1-based number).
var headings = []string{"Chapter one.", "Chapter two.", "Chapter three.", "Chapter four.", "Chapter five."}

// cvWorker is the whisper pool for the op's tests. announced says, per book id,
// whether the narrator announces each chapter; every other line is narration.
type cvWorker struct {
	announced func(bookID string) bool
	silent    func(bookID string) bool // the worker hears nothing: no text, no segments
	err       error                    // a batch-level failure

	calls atomic.Int32
	// concurrency
	inFlight, peak atomic.Int32
	hold           func() // called while a call is in flight

	mu          sync.Mutex
	lastJournal transcribe.ResultJournal
}

func (w *cvWorker) fn(ctx context.Context, jobs map[string]transcribe.PathJob, opts transcribe.BatchOptions) (map[string]transcribe.BatchResult, error) {
	w.calls.Add(1)
	n := w.inFlight.Add(1)
	defer w.inFlight.Add(-1)
	for {
		p := w.peak.Load()
		if n <= p || w.peak.CompareAndSwap(p, n) {
			break
		}
	}
	w.mu.Lock()
	w.lastJournal = opts.Journal
	w.mu.Unlock()
	if w.hold != nil {
		w.hold()
	}
	if w.err != nil {
		return nil, w.err
	}
	out := map[string]transcribe.BatchResult{}
	for key, j := range jobs {
		bookID, _, _ := strings.Cut(key, "#w")
		off := j.Window.Offset
		r := transcribe.BatchResult{SegmentsReported: true, ClipSeconds: float64(j.Seconds), Segments: []transcribe.Segment{}}
		// The chapter whose boundary this window was cut around.
		idx := int((off + 5 - 100) / 300)
		at := 100 + 300*float64(idx) + 1
		text := "Bruce Wayne watched the city from the rooftop."
		if w.announced == nil || w.announced(bookID) {
			text = headings[idx%len(headings)]
		}
		r.Segments = append(r.Segments,
			transcribe.Segment{Start: at - off, End: at - off + 2.5, Text: text},
			transcribe.Segment{Start: at - off + 3, End: at - off + 7, Text: "Bruce Wayne watched the city from the rooftop."})
		if w.silent != nil && w.silent(bookID) {
			r.Segments = []transcribe.Segment{}
		}
		out[key] = r
	}
	return out, nil
}

// memJournal is an in-memory transcribe.ResultJournal.
type memJournal struct {
	mu sync.Mutex
	m  map[string]json.RawMessage
}

func (j *memJournal) Lookup(k string) (json.RawMessage, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	raw, ok := j.m[k]
	return raw, ok, nil
}
func (j *memJournal) Complete(k, _, _ string, result any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.m == nil {
		j.m = map[string]json.RawMessage{}
	}
	j.m[k] = raw
	return nil
}
func (j *memJournal) Invalidate(keys []string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, k := range keys {
		delete(j.m, k)
	}
	return nil
}
func (j *memJournal) len() int { j.mu.Lock(); defer j.mu.Unlock(); return len(j.m) }

// journalling makes the worker behave like the transport: a window already in
// the journal is served and not sent, every other is sent and its result
// journalled (silent ones too, as completePath does for a timed window).
func (w *cvWorker) journalling() func(context.Context, map[string]transcribe.PathJob, transcribe.BatchOptions) (map[string]transcribe.BatchResult, error) {
	return func(ctx context.Context, jobs map[string]transcribe.PathJob, opts transcribe.BatchOptions) (map[string]transcribe.BatchResult, error) {
		type entry struct {
			Text             string               `json:"text"`
			Segments         []transcribe.Segment `json:"segments,omitempty"`
			SegmentsReported bool                 `json:"segments_reported,omitempty"`
			ClipSeconds      float64              `json:"clip_seconds,omitempty"`
		}
		out := map[string]transcribe.BatchResult{}
		send := map[string]transcribe.PathJob{}
		for key, j := range jobs {
			if raw, ok, _ := opts.Journal.Lookup("w:" + key); ok {
				var e entry
				if err := json.Unmarshal(raw, &e); err != nil {
					return nil, err
				}
				out[key] = transcribe.BatchResult{Text: e.Text, Segments: e.Segments, SegmentsReported: e.SegmentsReported, ClipSeconds: e.ClipSeconds}
				continue
			}
			send[key] = j
		}
		if len(send) == 0 {
			return out, nil
		}
		sent, err := w.fn(ctx, send, opts)
		if err != nil {
			return nil, err
		}
		for key, r := range sent {
			texts := make([]string, 0, len(r.Segments))
			for _, sg := range r.Segments {
				texts = append(texts, sg.Text)
			}
			r.Text = strings.Join(texts, " ")
			out[key] = r
			if err := opts.Journal.Complete("w:"+key, "ep", "m", entry{Text: r.Text, Segments: r.Segments, SegmentsReported: r.SegmentsReported, ClipSeconds: r.ClipSeconds}); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
}

func newCVEnv(s *cvStore, w *cvWorker, rep *resultReporter) chaptersVerifyEnv {
	return chaptersVerifyEnv{
		Reads: s, Chapters: s.chaptersOf, Tags: s,
		Transcribe: w.fn, Preflight: func(context.Context) error { return nil },
		Resolves: func(string) bool { return true },
		Slots:    func() int { return 4 },
		// The engine part: HEAD's reporter in preview mode; runCV sets the mode
		// the params ask for.
		t6g4Base: t6g4HeadBase(rep, false, nil, nil),
	}
}

func runCV(t *testing.T, env chaptersVerifyEnv, params string) (chaptersVerifyResult, error) {
	t.Helper()
	var p chaptersVerifyHeadParams
	require.NoError(t, json.Unmarshal([]byte(params), &p))
	dryRun, err := opmode.ResolveDryRun(chaptersVerifyID, p.DryRun, p.DryRunCamel)
	if err != nil {
		return chaptersVerifyResult{}, err
	}
	env.Live = !dryRun
	return runChaptersVerifyCore(context.Background(), p.chaptersVerifyParams, env)
}

func cvRowOf(t *testing.T, res chaptersVerifyResult, id string) chaptersVerifyRow {
	t.Helper()
	for _, r := range res.Rows {
		if r.BookID == id {
			return r
		}
	}
	t.Fatalf("no row for %s in %+v", id, res.Rows)
	return chaptersVerifyRow{}
}

func TestChaptersVerify_PreviewPlansAndCallsNoWorker(t *testing.T) {
	s := newCVStore()
	s.add("bk-a", "The Long Halloween", 5)
	s.add("bk-b", "The Killing Joke", 3)
	w := &cvWorker{}
	for _, params := range []string{`{}`, `{"dry_run":true}`, `{"dryRun":true}`} {
		res, err := runCV(t, newCVEnv(s, w, &resultReporter{}), params)
		require.NoError(t, err, params)
		require.True(t, res.DryRun)
		require.Equal(t, 2, res.Selected)
		require.Equal(t, 8, res.Windows, "5 + 3 windows")
		require.Equal(t, 8*20, res.AudioSec)
		require.Equal(t, map[string]int{chaptersVerifyPlanned: 2}, res.Outcomes)
		require.False(t, res.Journal, "a preview opens no journal")
	}
	require.Zero(t, w.calls.Load(), "a preview must not call the worker")
}

func TestChaptersVerify_PreviewNeedsNoWorkerCapability(t *testing.T) {
	s := newCVStore()
	s.add("bk-a", "The Long Halloween", 3)
	env := newCVEnv(s, &cvWorker{}, &resultReporter{})
	env.Preflight = func(context.Context) error { return errors.New("no worker") }
	env.Slots = func() int { return 0 }
	_, err := runCV(t, env, `{}`)
	require.NoError(t, err)
}

func TestChaptersVerify_LiveVerdicts(t *testing.T) {
	s := newCVStore()
	s.add("bk-pass", "The Long Halloween", 5)
	s.add("bk-fail", "The Killing Joke", 5)
	w := &cvWorker{announced: func(id string) bool { return id != "bk-fail" }}
	rep := &resultReporter{}
	res, err := runCV(t, newCVEnv(s, w, rep), `{"dry_run":false}`)
	require.NoError(t, err)
	require.False(t, res.DryRun)

	pass := cvRowOf(t, res, "bk-pass")
	require.Equal(t, "pass", pass.Outcome)
	require.Equal(t, 5, pass.Confirmed)
	require.Equal(t, 5, pass.Windows)

	// A narrator who announces nothing neither confirms nor refutes the set.
	un := cvRowOf(t, res, "bk-fail")
	require.Equal(t, "unannounced", un.Outcome)
	require.Equal(t, 0, un.Confirmed)
	require.Len(t, un.Unconfirmed, 5, "every boundary's reason is kept")
	require.Equal(t, "no_announcement", un.Unconfirmed[0].Reason)

	require.Equal(t, map[string]int{"pass": 1, "unannounced": 1}, res.Outcomes)
	require.Equal(t, 10, res.Windows)
}

func TestChaptersVerify_WorkerUnavailableFailsTheRunWithoutVerdicts(t *testing.T) {
	s := newCVStore()
	s.add("bk-a", "The Long Halloween", 3)
	s.add("bk-b", "The Killing Joke", 3)
	w := &cvWorker{err: &transcribe.TransportError{Endpoints: []string{"http://192.0.2.7:8000"}, Err: errors.New("connection refused")}}
	rep := &resultReporter{}
	res, err := runCV(t, newCVEnv(s, w, rep), `{"dry_run":false}`)
	require.Error(t, err, "a run that checked nothing is not a clean run")
	require.Contains(t, err.Error(), "did not answer")
	for _, r := range res.Rows {
		require.Equal(t, "incomplete", r.Outcome)
		require.Equal(t, "worker_unavailable", r.Cause)
		require.NotContains(t, r.Detail, "192.0.2.7")
	}
	require.Len(t, res.Rows, 2, "the rows are still reported")
}

func TestChaptersVerify_SomeWorkerFailuresAreRetriedLaterNotFatal(t *testing.T) {
	s := newCVStore()
	s.add("bk-a", "The Long Halloween", 3)
	s.add("bk-b", "The Killing Joke", 3)
	var n atomic.Int32
	w := &cvWorker{}
	env := newCVEnv(s, w, &resultReporter{})
	inner := w.fn
	env.Transcribe = func(ctx context.Context, jobs map[string]transcribe.PathJob, o transcribe.BatchOptions) (map[string]transcribe.BatchResult, error) {
		if n.Add(1) == 1 {
			return nil, &transcribe.TransportError{Err: errors.New("connection reset")}
		}
		return inner(ctx, jobs, o)
	}
	env.Slots = func() int { return 1 } // serial, so which book fails first is fixed
	res, err := runCV(t, env, `{"dry_run":false}`)
	require.NoError(t, err)
	require.Equal(t, map[string]int{"incomplete": 1, "pass": 1}, res.Outcomes)
	require.Equal(t, map[string]int{"worker_unavailable": 1}, res.Causes)
}

func TestChaptersVerify_StaleDurationIsIncomplete(t *testing.T) {
	s := newCVStore()
	s.add("bk-a", "The Long Halloween", 5)
	short := 1000 // the stored duration is shorter than the last chapter's start
	s.files["bk-a"][0].Duration = &short
	w := &cvWorker{}
	res, err := runCV(t, newCVEnv(s, w, &resultReporter{}), `{"dry_run":false}`)
	require.NoError(t, err, "one book that cannot be judged is not the run's failure")
	r := cvRowOf(t, res, "bk-a")
	require.Equal(t, "incomplete", r.Outcome)
	require.Equal(t, "stale_duration", r.Cause)
	require.Zero(t, w.calls.Load(), "no window is asked of a file whose duration the chapters do not fit")
}

func TestChaptersVerify_SkipsAreCountedByReason(t *testing.T) {
	s := newCVStore()
	s.add("bk-ok", "The Long Halloween", 3)

	s.add("bk-one", "Year One", 1)

	s.add("bk-multi", "Hush", 3)
	s.files["bk-multi"] = append(s.files["bk-multi"], database.BookFile{ID: "bk-multi-f2", BookID: "bk-multi", FilePath: "/library/gotham/bk-multi-2.m4b"})

	s.add("bk-nofile", "Knightfall", 3)
	s.files["bk-nofile"] = nil

	s.add("bk-gone", "The Court of Owls", 3)
	gone := true
	s.books["bk-gone"].MarkedForDeletion = &gone

	s.add("bk-tagged", "Under the Red Hood", 3)
	s.tags["bk-tagged"] = []database.BookTag{{BookID: "bk-tagged", Tag: franchise.FranchiseTagPrefix + franchise.DoctorWho}}

	s.add("bk-bsg", "Dark Victory", 3)
	sid := 7
	s.books["bk-bsg"].SeriesID = &sid
	s.series = []database.Series{{ID: sid, Name: "Battlestar Galactica"}}

	s.add("bk-nochapters", "The Cult", 3)
	s.chapters["bk-nochapters"] = nil

	w := &cvWorker{}
	res, err := runCV(t, newCVEnv(s, w, &resultReporter{}), `{}`)
	require.NoError(t, err)
	require.Equal(t, 8, res.Scanned)
	require.Equal(t, 1, res.Eligible)
	require.Equal(t, []string{"bk-ok"}, []string{res.Rows[0].BookID})
	require.Equal(t, map[string]int{
		cvSkipNoChapters: 2, cvSkipMultiFile: 1, cvSkipNoFile: 1, cvSkipRetired: 1, cvSkipOwnerManual: 2,
	}, res.Skipped)
}

func TestChaptersVerify_LimitTakesTheFirstBooksByIDAndDefaultsToTwenty(t *testing.T) {
	s := newCVStore()
	for i := 0; i < 25; i++ {
		s.add(fmt.Sprintf("bk-%02d", i), "The Long Halloween", 3)
	}
	res, err := runCV(t, newCVEnv(s, &cvWorker{}, &resultReporter{}), `{}`)
	require.NoError(t, err)
	require.Equal(t, 25, res.Eligible)
	require.Equal(t, 20, res.Selected, "the default cohort is the 20-book sample")
	require.Equal(t, "bk-00", res.Rows[0].BookID)
	require.Equal(t, "bk-19", res.Rows[19].BookID)

	res, err = runCV(t, newCVEnv(s, &cvWorker{}, &resultReporter{}), `{"limit":3}`)
	require.NoError(t, err)
	require.Equal(t, []string{"bk-00", "bk-01", "bk-02"}, []string{res.Rows[0].BookID, res.Rows[1].BookID, res.Rows[2].BookID})
}

func TestChaptersVerify_ExplicitBookIDsAreSubjectToTheSameRules(t *testing.T) {
	s := newCVStore()
	s.add("bk-a", "The Long Halloween", 3)
	s.add("bk-b", "The Killing Joke", 3)
	s.tags["bk-b"] = []database.BookTag{{BookID: "bk-b", Tag: franchise.FranchiseTagPrefix + franchise.BigFinish}}
	res, err := runCV(t, newCVEnv(s, &cvWorker{}, &resultReporter{}), `{"book_ids":["bk-b","bk-a","bk-a"]}`)
	require.NoError(t, err)
	require.Zero(t, s.listed.Load(), "an explicit cohort does not enumerate the library")
	require.Equal(t, 2, res.Scanned, "a repeated id is one book")
	require.Equal(t, 1, res.Selected)
	require.Equal(t, 1, res.Skipped[cvSkipOwnerManual], "an explicit id does not bypass the owner-manual guard")
}

func TestChaptersVerify_LivePreflightStopsBeforeTheLibraryIsRead(t *testing.T) {
	s := newCVStore()
	s.add("bk-a", "The Long Halloween", 3)
	w := &cvWorker{}
	env := newCVEnv(s, w, &resultReporter{})
	env.Preflight = func(context.Context) error { return errors.New("no whisper worker can take timed path jobs") }
	_, err := runCV(t, env, `{"dry_run":false}`)
	require.ErrorContains(t, err, "timed path jobs")
	require.Zero(t, s.listed.Load())
	require.Zero(t, w.calls.Load())

	env = newCVEnv(s, w, &resultReporter{})
	env.Slots = func() int { return 0 }
	_, err = runCV(t, env, `{"dry_run":false}`)
	require.ErrorContains(t, err, "no whisper endpoint")
}

func TestChaptersVerify_TheJournalReachesThePool(t *testing.T) {
	s := newCVStore()
	s.add("bk-a", "The Long Halloween", 3)
	w := &cvWorker{}
	env := newCVEnv(s, w, &resultReporter{})
	j := &cvJournal{}
	env.Journal = j
	res, err := runCV(t, env, `{"dry_run":false}`)
	require.NoError(t, err)
	require.True(t, res.Journal)
	w.mu.Lock()
	defer w.mu.Unlock()
	// The pool gets the book's own wrapper (which can forget a silent book's
	// windows), over the run's journal.
	wrapped, ok := w.lastJournal.(*cvSilentJournal)
	require.True(t, ok, "the pool must be handed the per-book journal wrapper, got %T", w.lastJournal)
	require.Equal(t, transcribe.ResultJournal(j), wrapped.ResultJournal, "windows already transcribed must be served from the journal")
}

type cvJournal struct{}

func (*cvJournal) Lookup(string) (json.RawMessage, bool, error) { return nil, false, nil }
func (*cvJournal) Complete(_, _, _ string, _ any) error         { return nil }
func (*cvJournal) Invalidate([]string) error                    { return nil }

// ---- fix round for #5218 ---------------------------------------------------

// A book waiting in the whisper pool must keep the op's liveness clock moving:
// the 30-minute ProgressTimeout reads only that clock, and no book finishing
// during a long queue wait is not a stuck op.
func TestChaptersVerify_ABookWaitingOnTheWorkerKeepsTheRunAlive(t *testing.T) {
	orig := whisperWaitTickInterval
	whisperWaitTickInterval = 5 * time.Millisecond
	t.Cleanup(func() { whisperWaitTickInterval = orig })
	s := newCVStore()
	s.add("bk-a", "The Long Halloween", 3)
	w := &cvWorker{hold: func() { time.Sleep(120 * time.Millisecond) }}
	rep := &liveRep{} // the registry's reporter stamps liveness; the test fakes do not
	env := newCVEnv(s, w, &resultReporter{})
	env.t6g4Base = t6g4HeadBase(rep, false, nil, nil)
	_, err := runCV(t, env, `{"dry_run":false}`)
	require.NoError(t, err)
	require.GreaterOrEqual(t, rep.touches.Load(), int64(3), "a 120ms wait with a 5ms interval stamped liveness only %d time(s)", rep.touches.Load())
}

// A file that is not on this server is answered without a worker round trip,
// in a preview and in a live run.
func TestChaptersVerify_AMissingFileIsIncompleteWithoutAWorkerCall(t *testing.T) {
	s := newCVStore()
	s.add("bk-here", "The Long Halloween", 3)
	s.add("bk-gone", "The Killing Joke", 3)
	w := &cvWorker{}
	for _, params := range []string{`{"dry_run":false}`, `{}`} {
		w.calls.Store(0)
		env := newCVEnv(s, w, &resultReporter{})
		var statted []string
		var mu sync.Mutex
		env.Resolves = func(path string) bool {
			mu.Lock()
			statted = append(statted, path)
			mu.Unlock()
			return !strings.Contains(path, "bk-gone")
		}
		res, err := runCV(t, env, params)
		require.NoError(t, err, params)
		gone := cvRowOf(t, res, "bk-gone")
		require.Equal(t, "incomplete", gone.Outcome, params)
		require.Equal(t, "file_missing", gone.Cause, params)
		require.Zero(t, gone.Windows, "no window is planned or sent for a file that is not there")
		require.NotEqual(t, "incomplete", cvRowOf(t, res, "bk-here").Outcome, params)
		require.Contains(t, statted, "/library/gotham/bk-gone.m4b", "the FILE row's path is the one checked")
		if params != `{}` {
			require.Equal(t, int32(1), w.calls.Load(), "only the book whose file exists reaches the worker")
		}
	}
}

func TestChaptersVerify_TheCohortCapsAreRefusedNotTrimmed(t *testing.T) {
	s := newCVStore()
	s.add("bk-a", "The Long Halloween", 3)
	w := &cvWorker{}
	ids := func(n int) string {
		q := make([]string, n)
		for i := range q {
			q[i] = fmt.Sprintf("%q", fmt.Sprintf("bk-%03d", i))
		}
		return strings.Join(q, ",")
	}
	for name, params := range map[string]string{
		"limit over the cap":     `{"limit":201}`,
		"book_ids over the cap":  `{"book_ids":[` + ids(201) + `]}`,
		"limit with book_ids":    `{"limit":5,"book_ids":["bk-a"]}`,
		"live, limit over a cap": `{"dry_run":false,"limit":100000}`,
	} {
		_, err := runCV(t, newCVEnv(s, w, &resultReporter{}), params)
		require.Error(t, err, name)
		require.Zero(t, s.listed.Load(), name+": the library is not read for a refused request")
		require.Zero(t, w.calls.Load(), name)
	}
	// At the caps is fine.
	_, err := runCV(t, newCVEnv(s, w, &resultReporter{}), `{"limit":200}`)
	require.NoError(t, err)
	_, err = runCV(t, newCVEnv(s, w, &resultReporter{}), `{"book_ids":[`+ids(200)+`]}`)
	require.NoError(t, err)

	// The same rules refuse at start, before a run exists (an HTTP 400).
	check := (&Plugin{}).chaptersVerifyDef().Preview.StartCheck
	require.NotNil(t, check)
	raw := func(js string) map[string]json.RawMessage {
		var m map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(js), &m))
		return m
	}
	require.Error(t, check(raw(`{"limit":201}`), false))
	require.Error(t, check(raw(`{"book_ids":[`+ids(201)+`]}`), true))
	require.Error(t, check(raw(`{"limit":3,"book_ids":["bk-a"]}`), false))
	require.NoError(t, check(raw(`{"limit":200}`), true))
}

// book_ids is checked in full: the default limit of 20 must not cut it.
func TestChaptersVerify_AnExplicitListIsNeverCutToTheLimit(t *testing.T) {
	s := newCVStore()
	ids := make([]string, 25)
	for i := range ids {
		ids[i] = fmt.Sprintf("bk-%02d", i)
		s.add(ids[i], "The Long Halloween", 3)
	}
	raw, err := json.Marshal(map[string]any{"book_ids": ids})
	require.NoError(t, err)
	res, err := runCV(t, newCVEnv(s, &cvWorker{}, &resultReporter{}), string(raw))
	require.NoError(t, err)
	require.Equal(t, 25, res.Selected, "an explicit list is checked in full")
	require.Len(t, res.Rows, 25)
	require.Zero(t, res.Limit, "no limit applied to an explicit list")
}

// One book that announces nothing must not put hundreds of boundaries on the
// op's result row: the first ones are listed and the rest counted.
func TestChaptersVerify_UnconfirmedBoundariesAreCappedWithATruncatedCount(t *testing.T) {
	s := newCVStore()
	s.add("bk-long", "The Long Halloween", 40)
	long := 20000
	s.files["bk-long"][0].Duration = &long
	w := &cvWorker{announced: func(string) bool { return false }}
	res, err := runCV(t, newCVEnv(s, w, &resultReporter{}), `{"dry_run":false}`)
	require.NoError(t, err)
	row := cvRowOf(t, res, "bk-long")
	require.Equal(t, "unannounced", row.Outcome)
	require.Len(t, row.Unconfirmed, chaptersVerifyMaxUnconfirmed)
	require.Equal(t, 40-chaptersVerifyMaxUnconfirmed, row.UnconfirmedTruncated)
	require.Equal(t, 0, row.Unconfirmed[0].Index, "the first boundaries by index are the ones kept")
	require.Equal(t, 40, row.Total, "the counts stay complete")
}

func TestChaptersVerify_TheRecallSignalReachesTheRow(t *testing.T) {
	row := fillVerifyRow(chaptersVerifyRow{BookID: "bk-a"}, chapterverify.Result{
		Outcome: chapterverify.OutcomePass, UnmatchedHeadings: 3,
	})
	require.Equal(t, 3, row.UnmatchedHeadings)
}

// A worker outage is logged (the stored record keeps no worker address, so the
// op's log is the only place the operator can read why), but only a handful of
// times: every book of an outage fails with the same error.
func TestChaptersVerify_WorkerUnavailableIsLoggedTheFirstFewTimes(t *testing.T) {
	s := newCVStore()
	for i := 0; i < 12; i++ {
		s.add(fmt.Sprintf("bk-%02d", i), "The Long Halloween", 3)
	}
	w := &cvWorker{err: &transcribe.TransportError{Endpoints: []string{"http://192.0.2.7:8000"}, Err: errors.New("connection refused")}}
	rep := &resultReporter{}
	_, _ = runCV(t, newCVEnv(s, w, rep), `{"dry_run":false}`)
	n := 0
	for _, l := range rep.logs {
		if strings.Contains(l, "the whisper pool did not answer") && strings.Contains(l, "connection refused") {
			n++
		}
	}
	require.GreaterOrEqual(t, n, 1, "the cause of a worker outage is logged")
	require.LessOrEqual(t, n, chaptersVerifyMaxErrLogs, "and only the first few")
}

// The Battlestar Galactica hold names the FILE row's path as well as the book
// row's: the file row is the one a window is cut from, and the book row's path
// is the stale one.
func TestChaptersVerify_TheBattlestarHoldReadsTheFileRowsPath(t *testing.T) {
	s := newCVStore()
	s.add("bk-ok", "The Long Halloween", 3)
	s.add("bk-file", "Dark Victory", 3)
	s.files["bk-file"][0].FilePath = "/library/gotham/Battlestar Galactica/bk-file.m4b"
	res, err := runCV(t, newCVEnv(s, &cvWorker{}, &resultReporter{}), `{}`)
	require.NoError(t, err)
	require.Equal(t, 1, res.Skipped[cvSkipOwnerManual], "a book whose file path says Battlestar is held")
	require.Equal(t, 1, res.Selected)
}

// no_speech is incomplete, and incomplete means "a later run asks again". A
// silent window is journalled like any other, so without forgetting it the repeat
// run would be served the same silence and be no_speech for good.
func TestChaptersVerify_ANoSpeechBookIsAskedAgainByTheNextRun(t *testing.T) {
	s := newCVStore()
	s.add("bk-quiet", "The Long Halloween", 5)
	s.add("bk-talks", "The Killing Joke", 5)
	w := &cvWorker{silent: func(id string) bool { return id == "bk-quiet" }}
	j := &memJournal{}
	run := func() chaptersVerifyResult {
		env := newCVEnv(s, w, &resultReporter{})
		env.Transcribe = w.journalling()
		env.Journal = j
		res, err := runCV(t, env, `{"dry_run":false}`)
		require.NoError(t, err)
		return res
	}
	res := run()
	require.Equal(t, "incomplete", cvRowOf(t, res, "bk-quiet").Outcome)
	require.Equal(t, "no_speech", cvRowOf(t, res, "bk-quiet").Cause)
	require.Equal(t, "pass", cvRowOf(t, res, "bk-talks").Outcome)
	require.Equal(t, 5, j.len(), "the book that was heard keeps its journalled windows; the silent book's are forgotten")
	require.Equal(t, int32(2), w.calls.Load())

	res = run()
	require.Equal(t, "no_speech", cvRowOf(t, res, "bk-quiet").Cause)
	require.Equal(t, int32(3), w.calls.Load(), "only the silent book is sent again; the other is served from the journal")

	// The worker hears the narration this time: the book is checked for real.
	w.silent = nil
	res = run()
	require.Equal(t, "pass", cvRowOf(t, res, "bk-quiet").Outcome, "a later run reaches a verdict once the audio is heard")
}

func TestChaptersVerify_BadParamsAreRefused(t *testing.T) {
	s := newCVStore()
	_, err := runCV(t, newCVEnv(s, &cvWorker{}, &resultReporter{}), `{"limit":-1}`)
	require.ErrorContains(t, err, "limit")
	_, err = runCV(t, newCVEnv(s, &cvWorker{}, &resultReporter{}), `{"dry_run":false,"dryRun":true}`)
	require.Error(t, err)
	env := newCVEnv(s, &cvWorker{}, &resultReporter{})
	env.Chapters = nil
	_, err = runCV(t, env, `{}`)
	require.ErrorContains(t, err, "does not persist chapters")
}

func TestChaptersVerify_ACancelledRunIsAnErrorNotAVerdictList(t *testing.T) {
	s := newCVStore()
	s.add("bk-a", "The Long Halloween", 3)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runChaptersVerifyCore(ctx, chaptersVerifyParams{}, newCVEnv(s, &cvWorker{}, &resultReporter{}))
	require.ErrorIs(t, err, context.Canceled)
}

// The books are checked concurrently, bounded by the whisper pool's size, and
// the run is clean under -race: rows are written one index per worker, the
// tallies are atomics, and Label (called inside the workers) reads only those.
func TestChaptersVerify_RunsBooksConcurrentlyUpToTheSlots(t *testing.T) {
	s := newCVStore()
	for i := 0; i < 12; i++ {
		s.add(fmt.Sprintf("bk-%02d", i), "The Long Halloween", 3)
	}
	var arrived atomic.Int32
	release := make(chan struct{})
	var once sync.Once
	w := &cvWorker{hold: func() {
		// Hold the first calls until two are in flight at once, which proves the
		// pool really overlaps books, then let everything through.
		if arrived.Add(1) >= 2 {
			once.Do(func() { close(release) })
		}
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
	}}
	env := newCVEnv(s, w, &resultReporter{})
	env.Slots = func() int { return 3 }
	res, err := runCV(t, env, `{"dry_run":false,"limit":12}`)
	require.NoError(t, err)
	require.Equal(t, 12, res.Outcomes["pass"])
	require.GreaterOrEqual(t, int(w.peak.Load()), 2, "books were checked one at a time")
	require.LessOrEqual(t, int(w.peak.Load()), 3, "the pool must not exceed the whisper slots")
	require.Equal(t, int32(12), w.calls.Load())
	ids := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		ids[i] = r.BookID
	}
	require.True(t, slices.IsSorted(ids), "rows are reported in book-id order whatever order the workers finished")
}

func TestChaptersVerify_TheResultKeepsNoWorkerAddress(t *testing.T) {
	s := newCVStore()
	s.add("bk-a", "The Long Halloween", 3)
	s.add("bk-b", "The Killing Joke", 3)
	w := &cvWorker{err: &transcribe.TransportError{Endpoints: []string{"http://192.0.2.9:8000"}, Err: errors.New("dial tcp 192.0.2.9:8000: refused")}}
	res, _ := runCV(t, newCVEnv(s, w, &resultReporter{}), `{"dry_run":false}`)
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "192.0.2.9")
}

// The op is declared preview-by-default and says what it writes. (The registry
// contract and the capability rules are enforced for every def, this one
// included, by plugin_test.go.)
func TestChaptersVerify_DefDeclaration(t *testing.T) {
	def := (&Plugin{}).chaptersVerifyDef()
	require.Equal(t, chaptersVerifyID, def.ID)
	require.NotNil(t, def.Run)
	require.Contains(t, def.Description, "dry_run defaults to true")
	require.Contains(t, def.Description, "WRITES NO CHAPTER")
	require.Equal(t, sdk.ResumeRequeue, def.ResumePolicy)
	var _ chapterverify.Transcriber = transcribe.TranscribeByPathBatch
}
