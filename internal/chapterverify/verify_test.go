// file: internal/chapterverify/verify_test.go
// guid: 8b2d6f40-17c3-4a95-b6e8-f0a3d5c7e194

package chapterverify

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
)

// fakeWorker is the whisper pool: it answers every window job from a synthetic
// book (says, on the book's timeline) the way the real worker does, with
// clip-relative segments and the clip length it cut. It records what it was
// asked.
type fakeWorker struct {
	mu   sync.Mutex
	says []announce
	// fileLen, when > 0, is the real length of the file: a window starting past
	// it is answered bad_request: offset_past_end, and one running past it is cut.
	fileLen float64
	// batchErr is returned as the batch-level error.
	batchErr error
	// mutate edits the answer for one key before it is returned.
	mutate func(key string, r *transcribe.BatchResult)
	// drop removes the answer for a key.
	drop func(key string) bool

	calls    int
	jobs     map[string]transcribe.PathJob
	lastOpts transcribe.BatchOptions
}

func (f *fakeWorker) transcribe(_ context.Context, jobs map[string]transcribe.PathJob, opts transcribe.BatchOptions) (map[string]transcribe.BatchResult, error) {
	f.mu.Lock()
	f.calls++
	f.jobs, f.lastOpts = jobs, opts
	f.mu.Unlock()
	if f.batchErr != nil {
		return nil, f.batchErr
	}
	out := make(map[string]transcribe.BatchResult, len(jobs))
	for key, j := range jobs {
		if f.drop != nil && f.drop(key) {
			continue
		}
		start := j.Window.Offset
		length := float64(j.Seconds)
		var r transcribe.BatchResult
		switch {
		case f.fileLen > 0 && start >= f.fileLen:
			r = transcribe.BatchResult{Error: transcribe.PathErrBadRequest + ": offset_past_end: window starts past the end of the file"}
		default:
			if f.fileLen > 0 && start+length > f.fileLen {
				length = f.fileLen - start
			}
			r = transcribe.BatchResult{SegmentsReported: true, ClipSeconds: length, Segments: []transcribe.Segment{}}
			for _, s := range f.says {
				d := s.dur
				if d == 0 {
					d = 2.5
				}
				if s.at < start || s.at+d > start+length {
					continue
				}
				r.Segments = append(r.Segments, transcribe.Segment{Start: s.at - start, End: s.at - start + d, Text: s.text})
				r.Text += s.text + " "
			}
		}
		if f.mutate != nil {
			f.mutate(key, &r)
		}
		out[key] = r
	}
	return out, nil
}

// announcedSet is a narrator who says each chapter's heading lag seconds after
// its proposed boundary, followed by a line of narration.
func announcedSet(chs []Chapter, lag float64) []announce {
	var says []announce
	for i, c := range chs {
		says = append(says, announce{at: c.StartSec + lag, text: numberedHeading(i)}, narration(c.StartSec+lag+3))
	}
	return says
}

func testBook(n int) Book {
	return Book{ID: "bk-batman", Path: "/library/gotham/the-long-halloween.m4b", DurationSec: 3000, Chapters: batmanChapters(n)}
}

func newVerifier(w *fakeWorker) Verifier {
	return Verifier{Transcribe: w.transcribe, Cfg: DefaultConfig()}
}

func mustVerify(t *testing.T, v Verifier, b Book) Result {
	t.Helper()
	res, err := v.Verify(context.Background(), b)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return res
}

func TestVerify_Pass(t *testing.T) {
	b := testBook(5)
	w := &fakeWorker{says: announcedSet(b.Chapters, 1)}
	res := mustVerify(t, newVerifier(w), b)
	if res.Outcome != OutcomePass || res.Verdict == nil || res.Verdict.Confirmed != 5 || res.Verdict.Shift != nil {
		t.Fatalf("want pass with 5 confirmed and no shift, got %+v verdict=%+v", res, res.Verdict)
	}
	// 300 s between chapters: five 20 s windows, nothing merged, nothing past
	// the planner's length.
	if res.Windows != 5 || res.AudioSec != 100 {
		t.Fatalf("windows=%d audio=%ds, want 5 windows and 100 s", res.Windows, res.AudioSec)
	}
	for key, j := range w.jobs {
		if j.Path != b.Path || j.Window == nil || j.Seconds != 20 || !strings.HasPrefix(key, b.ID+"#w") {
			t.Fatalf("job %s = %+v, want a 20 s window of the book's file keyed by its id", key, j)
		}
	}
}

func TestVerify_PassesTheJournalToThePool(t *testing.T) {
	b := testBook(3)
	w := &fakeWorker{says: announcedSet(b.Chapters, 1)}
	j := &stubJournal{}
	v := newVerifier(w)
	v.Journal = j
	mustVerify(t, v, b)
	if w.lastOpts.Journal != transcribe.ResultJournal(j) {
		t.Fatal("the journal was not handed to the pool: a repeat run would send every window again")
	}
}

type stubJournal struct{}

func (*stubJournal) Lookup(string) (json.RawMessage, bool, error) { return nil, false, nil }
func (*stubJournal) Complete(_, _, _ string, _ any) error         { return nil }
func (*stubJournal) Invalidate([]string) error                    { return nil }

func TestVerify_ShiftSuggested(t *testing.T) {
	b := testBook(6)
	w := &fakeWorker{says: announcedSet(b.Chapters, 4)}
	res := mustVerify(t, newVerifier(w), b)
	if res.Outcome != OutcomeShift || res.Verdict == nil || res.Verdict.Shift == nil {
		t.Fatalf("want shift_suggested, got %s (%+v)", res.Outcome, res.Verdict)
	}
	if got := res.Verdict.Shift.ShiftSec; math.Abs(got-4) > 0.6 {
		t.Fatalf("suggested shift = %.2f s, want about 4", got)
	}
}

// A narrator who never says a heading is no evidence about the set: speech at
// every boundary and no announcement anywhere is unannounced, not a refusal that
// would send the book to the next rung of the ladder.
func TestVerify_UnannouncedWhenTheNarrationHasNoHeadings(t *testing.T) {
	b := testBook(5)
	var says []announce
	for _, c := range b.Chapters {
		says = append(says, narration(c.StartSec+1))
	}
	res := mustVerify(t, newVerifier(&fakeWorker{says: says}), b)
	if res.Outcome != OutcomeUnannounced || res.Verdict == nil || res.Verdict.Refusal == nil {
		t.Fatalf("want unannounced carrying its refusal, got %s/%s", res.Outcome, res.Cause)
	}
	if len(res.Verdict.Refusal.Boundaries) != 5 || res.Verdict.Confirmed != 0 || res.Verdict.NoAnnouncement != 5 {
		t.Fatalf("the verdict must carry every boundary's numbers: %+v", res.Verdict)
	}
	if res.UnmatchedHeadings != 0 || res.Detail == "" {
		t.Fatalf("unmatched=%d detail=%q, want 0 and an explanation", res.UnmatchedHeadings, res.Detail)
	}
}

func TestVerify_UnannouncedWhenOnlyAFewAreAnnounced(t *testing.T) {
	b := testBook(10)
	var says []announce
	for i, c := range b.Chapters {
		if i < 3 {
			says = append(says, announce{at: c.StartSec + 1, text: numberedHeading(i)})
		}
		says = append(says, narration(c.StartSec+4))
	}
	res := mustVerify(t, newVerifier(&fakeWorker{says: says}), b)
	if res.Outcome != OutcomeUnannounced || res.Verdict.Confirmed != 3 || res.Verdict.Total != 10 {
		t.Fatalf("3 of 10 announced, the rest narrated without a heading: want unannounced (3/10), got %s %d/%d", res.Outcome, res.Verdict.Confirmed, res.Verdict.Total)
	}
}

// Headings heard in the windows but away from every boundary are evidence about
// the set (it is offset by more than the tolerance), so the refusal stays a Fail.
func TestVerify_FailWhenTheNarratorAnnouncesWhereTheSetDoesNotReach(t *testing.T) {
	b := testBook(10)
	var says []announce
	for i, c := range b.Chapters {
		says = append(says, narration(c.StartSec+1), announce{at: c.StartSec + 12, text: numberedHeading(i)})
	}
	res := mustVerify(t, newVerifier(&fakeWorker{says: says}), b)
	if res.Outcome != OutcomeFail || res.Verdict == nil || res.Verdict.Refusal == nil || res.Verdict.Confirmed != 0 {
		t.Fatalf("a set 12 s off its announcements must fail, got %s (%+v)", res.Outcome, res.Verdict)
	}
	if res.UnmatchedHeadings != 10 {
		t.Fatalf("unmatched headings = %d, want 10 (one beside each boundary)", res.UnmatchedHeadings)
	}
}

func TestVerify_FailWhenOnlyAFewAreAnnouncedAndTheRestAreElsewhere(t *testing.T) {
	// 3 of 10 confirmed, and a heading sits 12 s past each of two other boundaries.
	b := testBook(10)
	var says []announce
	for i, c := range b.Chapters {
		switch {
		case i < 3:
			says = append(says, announce{at: c.StartSec + 1, text: numberedHeading(i)})
		case i < 5:
			says = append(says, announce{at: c.StartSec + 12, text: numberedHeading(i)})
		}
		says = append(says, narration(c.StartSec+4))
	}
	res := mustVerify(t, newVerifier(&fakeWorker{says: says}), b)
	if res.Outcome != OutcomeFail || res.Verdict.Confirmed != 3 || res.UnmatchedHeadings != 2 {
		t.Fatalf("got %s confirmed=%d unmatched=%d, want fail 3 and 2", res.Outcome, res.Verdict.Confirmed, res.UnmatchedHeadings)
	}
}

// A silent recognition at most boundaries says nothing about the chapters.
func TestVerify_MostlySilentWindowsAreIncompleteNotRefused(t *testing.T) {
	b := testBook(10)
	var says []announce
	for i, c := range b.Chapters {
		if i < 4 { // 4 boundaries have speech, 6 are silent
			says = append(says, announce{at: c.StartSec + 1, text: numberedHeading(i)}, narration(c.StartSec+4))
		}
	}
	res := mustVerify(t, newVerifier(&fakeWorker{says: says}), b)
	if res.Outcome != OutcomeIncomplete || res.Cause != CauseNoSpeech || res.Verdict != nil {
		t.Fatalf("got %s/%s verdict=%v, want incomplete/no_speech with no verdict", res.Outcome, res.Cause, res.Verdict)
	}
	if !strings.Contains(res.Detail, "6 of 10") {
		t.Fatalf("detail %q lacks the count", res.Detail)
	}

	// Every window empty (a recogniser that returned nothing at all).
	res = mustVerify(t, newVerifier(&fakeWorker{}), b)
	if res.Outcome != OutcomeIncomplete || res.Cause != CauseNoSpeech {
		t.Fatalf("all silent: got %s/%s, want incomplete/no_speech", res.Outcome, res.Cause)
	}
}

func TestVerify_HalfSilentIsStillJudged(t *testing.T) {
	b := testBook(10)
	var says []announce
	for i, c := range b.Chapters {
		if i < 5 { // 5 announced, 5 silent: not MORE than half silent
			says = append(says, announce{at: c.StartSec + 1, text: numberedHeading(i)}, narration(c.StartSec+4))
		}
	}
	res := mustVerify(t, newVerifier(&fakeWorker{says: says}), b)
	if res.Outcome != OutcomeFail || res.Verdict == nil || res.Verdict.Confirmed != 5 || res.Verdict.NoSpeech != 5 {
		t.Fatalf("got %s %+v, want a judged fail with 5 confirmed and 5 silent", res.Outcome, res.Verdict)
	}
}

// The recall signal: a set can pass with every one of its boundaries announced
// and still skip a chapter the narrator announces between them.
func TestVerify_UnmatchedHeadingsAreCountedOnAPass(t *testing.T) {
	b := Book{ID: "bk-batman", Path: "/library/gotham/the-long-halloween.m4b", DurationSec: 3000, Chapters: []Chapter{
		{StartSec: 100, Title: "Year One"}, {StartSec: 130, Title: "Hush"}, {StartSec: 160, Title: "Knightfall"},
	}}
	says := []announce{
		{at: 101, text: numberedHeading(0)}, narration(104),
		{at: 112, text: numberedHeading(1)}, // a chapter the set does not have: 12 s after boundary 0, 18 s before boundary 1
		{at: 131, text: numberedHeading(2)}, narration(134),
		{at: 161, text: numberedHeading(3)}, narration(164),
	}
	res := mustVerify(t, newVerifier(&fakeWorker{says: says}), b)
	if res.Outcome != OutcomePass || res.Verdict.Confirmed != 3 {
		t.Fatalf("got %s %+v, want a pass with 3 confirmed", res.Outcome, res.Verdict)
	}
	if res.UnmatchedHeadings != 1 {
		t.Fatalf("unmatched headings = %d, want 1", res.UnmatchedHeadings)
	}
	// And a set whose every heading is accounted for reports none.
	res = mustVerify(t, newVerifier(&fakeWorker{says: announcedSet(testBook(5).Chapters, 1)}), testBook(5))
	if res.UnmatchedHeadings != 0 {
		t.Fatalf("an aligned set reports %d unmatched headings", res.UnmatchedHeadings)
	}
}

func TestVerify_WorkerUnavailableIsIncompleteAndKeepsNoAddress(t *testing.T) {
	b := testBook(4)
	terr := &transcribe.TransportError{Endpoints: []string{"http://192.0.2.7:8000"}, Err: errors.New("connection refused")}
	res := mustVerify(t, newVerifier(&fakeWorker{batchErr: terr}), b)
	if res.Outcome != OutcomeIncomplete || res.Cause != CauseWorkerUnavailable {
		t.Fatalf("got %s/%s, want incomplete/worker_unavailable", res.Outcome, res.Cause)
	}
	if strings.Contains(res.Detail, "192.0.2.7") {
		t.Fatalf("the stored detail names a worker address: %q", res.Detail)
	}
	if !errors.Is(res.Err, terr) {
		t.Fatalf("the full error must stay available to the caller's log, got %v", res.Err)
	}
	if res.Verdict != nil {
		t.Fatal("an unanswered batch must not carry a verdict")
	}
}

func TestVerify_NoAnswerWindowsAreWorkerUnavailable(t *testing.T) {
	for _, code := range []string{transcribe.PathErrWorkerFault, transcribe.PathErrRequestAbandoned, transcribe.PathErrWorkerMisconfigured} {
		b := testBook(3)
		w := &fakeWorker{says: announcedSet(b.Chapters, 1), mutate: func(_ string, r *transcribe.BatchResult) {
			*r = transcribe.BatchResult{Error: code + ": every worker failed"}
		}}
		res := mustVerify(t, newVerifier(w), b)
		if res.Outcome != OutcomeIncomplete || res.Cause != CauseWorkerUnavailable {
			t.Fatalf("%s: got %s/%s, want incomplete/worker_unavailable", code, res.Outcome, res.Cause)
		}
	}
}

func TestVerify_OffsetPastEndIsAStaleDurationNotAFailure(t *testing.T) {
	b := testBook(5) // chapters at 100, 400, 700, 1000, 1300; the file is really 1000 s
	w := &fakeWorker{says: announcedSet(b.Chapters, 1), fileLen: 1000}
	res := mustVerify(t, newVerifier(w), b)
	if res.Outcome != OutcomeIncomplete || res.Cause != CauseStaleDuration {
		t.Fatalf("got %s/%s, want incomplete/stale_duration: the window is wrong, not the file or the set", res.Outcome, res.Cause)
	}
	if !strings.Contains(res.Detail, "offset_past_end") || res.Verdict != nil {
		t.Fatalf("detail=%q verdict=%v", res.Detail, res.Verdict)
	}
}

func TestVerify_ClipShorterThanStoredDurationIsIncomplete(t *testing.T) {
	b := testBook(4) // last chapter at 1000, window [995, ...]
	w := &fakeWorker{says: announcedSet(b.Chapters, 1), fileLen: 998.5}
	res := mustVerify(t, newVerifier(w), b)
	if res.Outcome != OutcomeIncomplete || res.Cause != CauseClipShort {
		t.Fatalf("got %s/%s (%s), want incomplete/clip_short: the unheard boundary is not silence", res.Outcome, res.Cause, res.Detail)
	}
	if res.Truncated != 1 {
		t.Fatalf("truncated = %d, want the one clip the file ended inside", res.Truncated)
	}
}

func TestVerify_ATruncatedClipThatStillCoversItsBoundaryIsJudged(t *testing.T) {
	b := testBook(4)
	w := &fakeWorker{says: announcedSet(b.Chapters, 1), fileLen: 1010}
	res := mustVerify(t, newVerifier(w), b)
	if res.Outcome != OutcomePass || res.Truncated != 1 {
		t.Fatalf("got %s truncated=%d, want a pass over a 15 s final clip", res.Outcome, res.Truncated)
	}
}

func TestVerify_SegmentsProblem(t *testing.T) {
	b := testBook(3)
	for _, tc := range []struct{ name, problem, want string }{
		{"malformed", "segment 2: start -1 is negative", "start -1 is negative"},
		{"not reported", "", "did not report segments"},
	} {
		w := &fakeWorker{says: announcedSet(b.Chapters, 1), mutate: func(key string, r *transcribe.BatchResult) {
			if strings.HasSuffix(key, "#w1") {
				r.Segments, r.SegmentsReported, r.SegmentsProblem = nil, false, tc.problem
			}
		}}
		res := mustVerify(t, newVerifier(w), b)
		if res.Outcome != OutcomeIncomplete || res.Cause != CauseSegmentsUnusable || !strings.Contains(res.Detail, tc.want) {
			t.Fatalf("%s: got %s/%s %q", tc.name, res.Outcome, res.Cause, res.Detail)
		}
	}
}

// One window with a bad time is asked for once more, a second shorter, and when
// that fails too the other windows may still confirm the set.
func TestVerify_ABadSegmentTimeDoesNotLoseTheBook(t *testing.T) {
	b := testBook(8)
	for _, tc := range []struct {
		name      string
		bad       func(r *transcribe.BatchResult)
		secs      int // the clip length that is answered well, 0 for none
		confirmed int
	}{
		{"shorter clip works", func(r *transcribe.BatchResult) {
			r.Segments, r.SegmentsReported, r.SegmentsProblem = nil, false, "segment 1: end 3 is before start 4"
		}, 19, 8},
		{"shorter clip fails too", func(r *transcribe.BatchResult) {
			r.Segments, r.SegmentsReported, r.SegmentsProblem = nil, false, "segment 1: end 3 is before start 4"
		}, 0, 7},
		{"left out, shorter clip works", func(r *transcribe.BatchResult) {
			r.Segments, r.SegmentsReported = nil, false
		}, 19, 8},
		{"left out twice", func(r *transcribe.BatchResult) {
			r.Segments, r.SegmentsReported = nil, false
		}, 0, 7},
		{"time outside the clip", func(r *transcribe.BatchResult) {
			r.Segments = append(r.Segments, transcribe.Segment{Start: 29, End: 30, Text: "you"})
		}, 0, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &fakeWorker{says: announcedSet(b.Chapters, 1)}
			w.mutate = func(key string, r *transcribe.BatchResult) {
				if strings.HasSuffix(key, "#w3") && w.jobs[key].Seconds != tc.secs {
					tc.bad(r)
				}
			}
			res := mustVerify(t, newVerifier(w), b)
			if res.Outcome != OutcomePass || res.Verdict.Confirmed != tc.confirmed {
				t.Fatalf("got %s/%s %q %+v", res.Outcome, res.Cause, res.Detail, res.Verdict)
			}
			if w.calls != 2 || len(w.jobs) != 1 {
				t.Fatalf("asked %d times, last for %d windows; want one retry of the bad one", w.calls, len(w.jobs))
			}
		})
	}
}

func TestVerify_AWorkerWithoutSegmentsIsAskedOnce(t *testing.T) {
	b := testBook(3)
	w := &fakeWorker{says: announcedSet(b.Chapters, 1), mutate: func(_ string, r *transcribe.BatchResult) {
		r.Segments, r.SegmentsReported = nil, false
	}}
	res := mustVerify(t, newVerifier(w), b)
	if res.Outcome != OutcomeIncomplete || res.Cause != CauseSegmentsUnusable || w.calls != 1 {
		t.Fatalf("got %s/%s after %d requests, want incomplete/segments_unusable after one", res.Outcome, res.Cause, w.calls)
	}
}

func TestVerify_SegmentsOutsideTheClipAreIncompleteNotAVerdict(t *testing.T) {
	b := testBook(3)
	w := &fakeWorker{says: announcedSet(b.Chapters, 1), mutate: func(_ string, r *transcribe.BatchResult) {
		// Book-absolute times from a worker that ignored the offset.
		r.Segments = []transcribe.Segment{{Start: 900, End: 902, Text: "Chapter one."}}
	}}
	res := mustVerify(t, newVerifier(w), b)
	if res.Outcome != OutcomeIncomplete || res.Cause != CauseSegmentsUnusable {
		t.Fatalf("got %s/%s", res.Outcome, res.Cause)
	}
}

func TestVerify_WindowFailureKeepsTheCodeAndNotTheText(t *testing.T) {
	b := testBook(3)
	w := &fakeWorker{says: announcedSet(b.Chapters, 1), mutate: func(key string, r *transcribe.BatchResult) {
		if strings.HasSuffix(key, "#w0") {
			*r = transcribe.BatchResult{Error: transcribe.PathErrFFmpeg + ": cannot open /mnt/library/secret/path.m4b"}
		}
	}}
	res := mustVerify(t, newVerifier(w), b)
	if res.Outcome != OutcomeIncomplete || res.Cause != CauseWindowFailed || !strings.Contains(res.Detail, "ffmpeg_error") {
		t.Fatalf("got %s/%s %q", res.Outcome, res.Cause, res.Detail)
	}
	if strings.Contains(res.Detail, "/mnt/") {
		t.Fatalf("the worker's text, which can name a path, was kept: %q", res.Detail)
	}
}

func TestVerify_RejectedWindow(t *testing.T) {
	b := testBook(3)
	w := &fakeWorker{says: announcedSet(b.Chapters, 1), mutate: func(_ string, r *transcribe.BatchResult) {
		*r = transcribe.BatchResult{Error: transcribe.PathErrBadRequest + ": offset_invalid"}
	}}
	res := mustVerify(t, newVerifier(w), b)
	if res.Outcome != OutcomeIncomplete || res.Cause != CauseWindowRejected {
		t.Fatalf("got %s/%s, want incomplete/window_rejected", res.Outcome, res.Cause)
	}
}

func TestVerify_MissingAnswer(t *testing.T) {
	b := testBook(3)
	w := &fakeWorker{says: announcedSet(b.Chapters, 1), drop: func(key string) bool { return strings.HasSuffix(key, "#w2") }}
	res := mustVerify(t, newVerifier(w), b)
	if res.Outcome != OutcomeIncomplete || res.Cause != CauseMissingResult {
		t.Fatalf("got %s/%s, want incomplete/missing_result", res.Outcome, res.Cause)
	}
}

func TestVerify_TheMostActionableCauseIsReported(t *testing.T) {
	b := testBook(4)
	w := &fakeWorker{says: announcedSet(b.Chapters, 1), mutate: func(key string, r *transcribe.BatchResult) {
		switch {
		case strings.HasSuffix(key, "#w0"):
			*r = transcribe.BatchResult{Error: transcribe.PathErrFFmpeg + ": x"}
		case strings.HasSuffix(key, "#w1"):
			*r = transcribe.BatchResult{Error: transcribe.PathErrWorkerFault + ": x"}
		}
	}}
	res := mustVerify(t, newVerifier(w), b)
	if res.Cause != CauseWorkerUnavailable {
		t.Fatalf("cause = %s: an unreachable worker explains the other symptoms and must lead", res.Cause)
	}
}

func TestVerify_NeedsNoWorkerForABookThatCannotBeJudged(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(*Book)
		out   Outcome
		cause Cause
	}{
		{"no chapters", func(b *Book) { b.Chapters = nil }, OutcomeFail, CauseInvalidSet},
		{"not increasing", func(b *Book) { b.Chapters[2].StartSec = b.Chapters[1].StartSec }, OutcomeFail, CauseInvalidSet},
		{"negative start", func(b *Book) { b.Chapters[0].StartSec = -1 }, OutcomeFail, CauseInvalidSet},
		{"nan start", func(b *Book) { b.Chapters[0].StartSec = math.NaN() }, OutcomeFail, CauseInvalidSet},
		{"no path", func(b *Book) { b.Path = "  " }, OutcomeIncomplete, CauseNoFile},
		{"no duration", func(b *Book) { b.DurationSec = 0 }, OutcomeIncomplete, CauseStaleDuration},
		{"chapter past duration", func(b *Book) { b.DurationSec = b.Chapters[3].StartSec }, OutcomeIncomplete, CauseStaleDuration},
	}
	for _, tc := range cases {
		b := testBook(5)
		tc.edit(&b)
		w := &fakeWorker{}
		res := mustVerify(t, newVerifier(w), b)
		if res.Outcome != tc.out || res.Cause != tc.cause {
			t.Errorf("%s: got %s/%s, want %s/%s", tc.name, res.Outcome, res.Cause, tc.out, tc.cause)
		}
		if w.calls != 0 {
			t.Errorf("%s: the worker was called %d times for a book that needed no transcript", tc.name, w.calls)
		}
	}
}

func TestVerify_ACancelledContextIsAnErrorNotAVerdict(t *testing.T) {
	b := testBook(3)
	ctx, cancel := context.WithCancel(context.Background())
	v := Verifier{Cfg: DefaultConfig(), Transcribe: func(c context.Context, jobs map[string]transcribe.PathJob, o transcribe.BatchOptions) (map[string]transcribe.BatchResult, error) {
		cancel()
		return nil, &transcribe.TransportError{Err: c.Err()}
	}}
	if _, err := v.Verify(ctx, b); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled: a stopped run must not record the book as unreachable", err)
	}
}

func TestVerify_RejectsABadConfigAndAMissingTranscriber(t *testing.T) {
	b := testBook(3)
	bad := Verifier{Transcribe: (&fakeWorker{}).transcribe, Cfg: DefaultConfig()}
	bad.Cfg.Plan.LengthSec = 0
	if _, err := bad.Verify(context.Background(), b); err == nil {
		t.Fatal("a plan config with no window length must be an error")
	}
	if _, err := (Verifier{Cfg: DefaultConfig()}).Verify(context.Background(), b); err == nil {
		t.Fatal("a Verifier with no transcriber must be an error")
	}
}

func TestPlan_NeverAsksForMoreThanAWorkerTakes(t *testing.T) {
	// 150 chapters 5 s apart merge into one 765 s window.
	chs := make([]Chapter, 150)
	for i := range chs {
		chs[i] = Chapter{StartSec: 100 + 5*float64(i), Title: "The Long Halloween"}
	}
	b := Book{ID: "bk", Path: "/library/x.m4b", DurationSec: 5000, Chapters: chs}
	pl, early, err := (Verifier{Cfg: DefaultConfig()}).Plan(b)
	if err != nil || early != nil {
		t.Fatalf("plan: %v %v", err, early)
	}
	if len(pl.Order) < 2 {
		t.Fatalf("a 765 s stretch must be split, got %d job(s)", len(pl.Order))
	}
	prevEnd := -1.0
	for _, key := range pl.Order {
		j := pl.Jobs[key]
		if j.Seconds < 1 || j.Seconds > maxClipSec {
			t.Fatalf("%s asks for %d s, the worker takes 1..%d", key, j.Seconds, maxClipSec)
		}
		if j.Window.Offset < prevEnd {
			t.Fatalf("%s starts at %v, before the previous clip ends (%v)", key, j.Window.Offset, prevEnd)
		}
		prevEnd = j.Window.Offset + float64(j.Seconds)
	}
}

func TestPlan_RoundingUpNeverMakesTwoClipsOverlap(t *testing.T) {
	// Windows [95, 134.9] and [134.95, ...]: the first is 39.9 s long, which
	// rounds up to 40 s and would end at 135, 50 ms into the second.
	b := Book{ID: "bk", Path: "/library/x.m4b", DurationSec: 1000, Chapters: []Chapter{
		{StartSec: 100, Title: "Year One"}, {StartSec: 119.9, Title: "Hush"}, {StartSec: 139.95, Title: "Knightfall"},
	}}
	pl, early, err := (Verifier{Cfg: DefaultConfig()}).Plan(b)
	if err != nil || early != nil {
		t.Fatalf("plan: %v %v", err, early)
	}
	if len(pl.Order) != 2 {
		t.Fatalf("want two clips, got %d", len(pl.Order))
	}
	first, second := pl.Jobs[pl.Order[0]], pl.Jobs[pl.Order[1]]
	if end := first.Window.Offset + float64(first.Seconds); end > second.Window.Offset {
		t.Fatalf("first clip ends at %v, past the second's start %v: one heading would get two identities", end, second.Window.Offset)
	}
	// And the whole job still runs: the pool accepts what the planner produced.
	w := &fakeWorker{says: announcedSet(b.Chapters, 1)}
	if res := mustVerify(t, newVerifier(w), b); res.Cause == CauseSegmentsUnusable {
		t.Fatalf("the matcher refused the clips: %s", res.Detail)
	}
}

func TestPlan_ReportsTheCostOfALiveRun(t *testing.T) {
	pl, early, err := (Verifier{Cfg: DefaultConfig()}).Plan(testBook(5))
	if err != nil || early != nil {
		t.Fatalf("plan: %v %v", err, early)
	}
	if len(pl.Order) != 5 || pl.AudioSec() != 100 {
		t.Fatalf("plan = %d clips, %d s; want 5 clips and 100 s", len(pl.Order), pl.AudioSec())
	}
}

func TestVerify_IsSafeToShareAcrossGoroutines(t *testing.T) {
	b := testBook(5)
	w := &fakeWorker{says: announcedSet(b.Chapters, 1)}
	v := newVerifier(w)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res, err := v.Verify(context.Background(), b); err != nil || res.Outcome != OutcomePass {
				t.Errorf("concurrent verify: %v %s", err, res.Outcome)
			}
		}()
	}
	wg.Wait()
}

// splitBook is 150 chapters 5 s apart from a non-integer start: one 765 s window
// after merging, so it is cut into a 600 s piece and a remainder.
func splitBook(start float64) Book {
	chs := make([]Chapter, 150)
	for i := range chs {
		chs[i] = Chapter{StartSec: start + 5*float64(i), Title: "The Long Halloween"}
	}
	return Book{ID: "bk-batman", Path: "/library/gotham/the-long-halloween.m4b", DurationSec: 5000, Chapters: chs}
}

func TestPlan_SplitPiecesLeaveNoGapForANonIntegerStart(t *testing.T) {
	// 429.323 + 600 is not exactly 1029.323 minus 429.323 in float: the old
	// accumulate-and-floor asked for 599 s and left a second of the book uncovered.
	for _, start := range []float64{429.323, 100, 99.999, 1234.5678} {
		b := splitBook(start)
		pl, early, err := (Verifier{Cfg: DefaultConfig()}).Plan(b)
		if err != nil || early != nil {
			t.Fatalf("start %v: plan: %v %v", start, err, early)
		}
		if len(pl.Order) < 2 {
			t.Fatalf("start %v: a 765 s stretch must be split, got %d job(s)", start, len(pl.Order))
		}
		wantFirst := start - 5
		for i, key := range pl.Order {
			j := pl.Jobs[key]
			if i == 0 && j.Window.Offset != wantFirst {
				t.Fatalf("start %v: first clip starts at %v, want %v", start, j.Window.Offset, wantFirst)
			}
			if i < len(pl.Order)-1 {
				if j.Seconds != maxClipSec {
					t.Fatalf("start %v: clip %d asks for %d s, every piece but the last is exactly %d", start, i, j.Seconds, maxClipSec)
				}
				next := pl.Jobs[pl.Order[i+1]].Window.Offset
				if gap := next - (j.Window.Offset + float64(j.Seconds)); math.Abs(gap) > 1e-6 {
					t.Fatalf("start %v: clip %d ends %v s from the next one's start (a gap leaves audio unchecked, an overlap is refused)", start, i, gap)
				}
			}
		}
		last := pl.Jobs[pl.Order[len(pl.Order)-1]]
		if end := last.Window.Offset + float64(last.Seconds); end < b.Chapters[149].StartSec+15 {
			t.Fatalf("start %v: the clips end at %v, before the last boundary's window (%v)", start, end, b.Chapters[149].StartSec+15)
		}
	}
}

func TestVerify_ASplitWindowAtANonIntegerStartIsJudgedNotIncomplete(t *testing.T) {
	b := splitBook(429.323)
	// One chapter starts in the second the old 599 s clip left uncovered
	// (start - 5 + 599 .. start - 5 + 600).
	extra := Chapter{StartSec: 429.323 + 594.5, Title: "Knightfall"}
	b.Chapters = append(b.Chapters[:119:119], append([]Chapter{extra}, b.Chapters[119:]...)...)
	var says []announce
	for i, c := range b.Chapters {
		// spelled covers 1..100; the narrator starts over after chapter ninety-nine.
		says = append(says, announce{at: c.StartSec + 1, text: numberedHeading(i % 99)}, narration(c.StartSec+4))
	}
	w := &fakeWorker{says: says, fileLen: 5000}
	res := mustVerify(t, newVerifier(w), b)
	if res.Outcome != OutcomePass {
		t.Fatalf("got %s/%s (%s); a set whose every boundary is announced must pass, with no second of the book left uncovered", res.Outcome, res.Cause, res.Detail)
	}
}
