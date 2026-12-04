// file: internal/transcribe/segments_test.go
// version: 1.0.0
// guid: c41e7a58-2d90-4f36-b8a3-6e0f9d1b5c27
// last-edited: 2026-12-03

package transcribe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// Segment fixtures are Batman comic titles, in seconds from the clip's start.
var (
	segOwls = Segment{Start: 0, End: 2.5, Text: "Chapter One: The Court of Owls"}
	segYear = Segment{Start: 2.5, End: 6, Text: "Year One"}
)

func TestDecodeSegments(t *testing.T) {
	cases := []struct {
		name         string
		raw          string // "" means the field is absent
		want         []Segment
		wantReported bool
		wantProblem  string // substring; "" means none
	}{
		{name: "absent", raw: ""},
		{name: "null", raw: "null"},
		{name: "empty array is no speech, not unknown", raw: "[]", want: []Segment{}, wantReported: true},
		{
			name:         "two segments",
			raw:          `[{"start":0,"end":2.5,"text":"Chapter One: The Court of Owls"},{"start":2.5,"end":6,"text":"Year One"}]`,
			want:         []Segment{segOwls, segYear},
			wantReported: true,
		},
		{
			name:         "text is trimmed, extra keys ignored, equal times fine",
			raw:          `[{"start":4,"end":4,"text":"  Hush ","tokens":[1,2],"avg_logprob":-0.1}]`,
			want:         []Segment{{Start: 4, End: 4, Text: "Hush"}},
			wantReported: true,
		},
		{name: "not an array", raw: `{"start":0}`, wantProblem: "not an array"},
		{name: "a string", raw: `"Year One"`, wantProblem: "not an array"},
		{name: "start is a string", raw: `[{"start":"0","end":1,"text":"x"}]`, wantProblem: "segment 0"},
		{name: "text is a number", raw: `[{"start":0,"end":1,"text":7}]`, wantProblem: "segment 0"},
		{name: "item is not an object", raw: `["Robin"]`, wantProblem: "segment 0"},
		{name: "missing start", raw: `[{"end":1,"text":"x"}]`, wantProblem: "required"},
		{name: "missing end", raw: `[{"start":0,"text":"x"}]`, wantProblem: "required"},
		{name: "missing text", raw: `[{"start":0,"end":1}]`, wantProblem: "required"},
		{name: "null start", raw: `[{"start":null,"end":1,"text":"x"}]`, wantProblem: "required"},
		{name: "negative start", raw: `[{"start":-0.5,"end":1,"text":"x"}]`, wantProblem: "negative"},
		{name: "end before start", raw: `[{"start":3,"end":2,"text":"x"}]`, wantProblem: "before start"},
		{name: "time too large for a float", raw: `[{"start":0,"end":1e999,"text":"x"}]`, wantProblem: "segment 0"},
		{
			// One bad segment voids the list: the segment lost could be the one that
			// holds the announcement, and a check must not read that as absence.
			name:        "one bad segment in a good list voids the list",
			raw:         `[{"start":0,"end":1,"text":"Robin"},{"start":2,"end":1,"text":"Joker"},{"start":3,"end":4,"text":"Penguin"}]`,
			wantProblem: "segment 1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var raw json.RawMessage
			if tc.raw != "" {
				raw = json.RawMessage(tc.raw)
			}
			got, reported, problem := decodeSegments(raw)
			if tc.wantProblem != "" {
				if got != nil || reported {
					t.Errorf("a malformed list returned segments=%v reported=%v, want nil,false", got, reported)
				}
				if !strings.Contains(problem, tc.wantProblem) {
					t.Errorf("problem = %q, want it to contain %q", problem, tc.wantProblem)
				}
				return
			}
			if problem != "" {
				t.Fatalf("unexpected problem %q", problem)
			}
			if reported != tc.wantReported {
				t.Errorf("reported = %v, want %v", reported, tc.wantReported)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("segments = %#v, want %#v", got, tc.want)
			}
			if tc.wantReported && got == nil {
				t.Error("a reported list must be non-nil, or no speech reads as unknown")
			}
		})
	}
}

// timedJobs returns one timed job per entry of offsets, each on its own real file
// (so the journal's stat signature works). The files hold no audio.
func timedJobs(t *testing.T, offsets map[string]float64) map[string]PathJob {
	t.Helper()
	files := pathJobs(t, len(offsets))
	out := map[string]PathJob{}
	i := 0
	for id, off := range offsets {
		src := files["book-"+string(rune('a'+i))]
		out[id] = PathJob{Path: src.Path, Seconds: 20, Window: &PathWindow{Offset: off}}
		i++
	}
	return out
}

// timedAnswer is what a path_windows worker answers for a job: the offset echoed
// when the job carried one, and segs as the "segments" value when non-nil.
func timedAnswer(job map[string]any, segs any) map[string]any {
	a := map[string]any{"text": "heard", "error": nil}
	if off, ok := job["offset"]; ok {
		a["offset"] = off
	}
	if segs != nil {
		a["segments"] = segs
	}
	return a
}

func TestTranscribeByPathBatch_UntimedRequestsAreByteForByteUnchanged(t *testing.T) {
	w := newPathWorker(t, pathHealth(nil))
	useEndpoints(t, 0, w.srv.URL)
	jobs := pathJobs(t, 2)
	res, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for id, j := range jobs {
		got := w.jobsSeen()[id]
		if len(got) != 2 || got["path"] != j.Path || got["seconds"] != float64(j.Seconds) {
			t.Errorf("%s: request job = %v, want only path and seconds", id, got)
		}
		if r := res[id]; r.Segments != nil || r.SegmentsReported || r.SegmentsProblem != "" {
			t.Errorf("%s: an untimed job came back with segment state: %+v", id, r)
		}
	}
}

func TestTranscribeByPathBatch_TimedJobSendsOffsetAndSegmentsFlagAndReturnsSegments(t *testing.T) {
	w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	w.respond = func(_ string, job map[string]any) map[string]any {
		return timedAnswer(job, []map[string]any{
			{"start": 0, "end": 2.5, "text": "Chapter One: The Court of Owls"},
			{"start": 2.5, "end": 6, "text": "Year One"},
		})
	}
	useEndpoints(t, 0, w.srv.URL)
	jobs := timedJobs(t, map[string]float64{"zero": 0, "mid": 125.5})
	res, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	seen := w.jobsSeen()
	for id, want := range map[string]float64{"zero": 0, "mid": 125.5} {
		if seen[id]["offset"] != want || seen[id]["segments"] != true {
			t.Errorf("%s: request job = %v, want offset=%v segments=true", id, seen[id], want)
		}
		r := res[id]
		if r.Error != "" || r.Text != "heard" || !r.SegmentsReported || !reflect.DeepEqual(r.Segments, []Segment{segOwls, segYear}) {
			t.Errorf("%s: result = %+v", id, r)
		}
	}
}

func TestTranscribeByPathBatch_TimedJobIsRefusedByAWorkerWithoutPathWindows(t *testing.T) {
	// A worker that has the path pipeline but predates windows would cut from the
	// start of the file and ignore the offset: never send it a timed job.
	w := newPathWorker(t, pathHealth(nil))
	useEndpoints(t, 0, w.srv.URL)
	_, err := TranscribeByPathBatch(context.Background(), timedJobs(t, map[string]float64{"k": 30}), BatchOptions{})
	requireTransport(t, err, "path_windows")
	if w.postCount() != 0 {
		t.Errorf("a worker without path_windows received %d POSTs, want 0", w.postCount())
	}
}

func TestTranscribeByPathBatch_MixedPoolSendsTimedJobsOnlyToWindowWorkers(t *testing.T) {
	windows := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	windows.respond = func(_ string, job map[string]any) map[string]any {
		return timedAnswer(job, []any{map[string]any{"start": 0, "end": 2.5, "text": "Year One"}})
	}
	older := newPathWorker(t, pathHealth(nil)) // path pipeline, no windows
	useEndpoints(t, 0, older.srv.URL, windows.srv.URL)
	res, err := TranscribeByPathBatch(context.Background(),
		timedJobs(t, map[string]float64{"a": 5, "b": 50, "c": 500}), BatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if older.postCount() != 0 {
		t.Errorf("the worker without path_windows received %d POSTs, want 0", older.postCount())
	}
	for id, r := range res {
		if r.Error != "" || !r.SegmentsReported {
			t.Errorf("%s: %+v", id, r)
		}
	}
	// An untimed request in the same pool is gated as it always was.
	if _, err := TranscribeByPathBatch(context.Background(), pathJobs(t, 3), BatchOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestTranscribeByPathBatch_TimedAnswerWithoutTheOffsetEchoIsAWorkerFault(t *testing.T) {
	// A worker restarted onto an older build after /health admitted it answers a
	// timed job with the text of the START of the file. That is wrong audio, not a
	// transcript: it must not reach the caller as one.
	w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	w.respond = func(key string, job map[string]any) map[string]any {
		switch key {
		case "echoes":
			return timedAnswer(job, []any{map[string]any{"start": 0, "end": 2.5, "text": "Year One"}})
		case "wrong":
			a := timedAnswer(job, []any{map[string]any{"start": 0, "end": 2.5, "text": "Year One"}})
			a["offset"] = 0.0 // applied a different offset than asked
			return a
		default: // "silent": no echo at all, segments and all
			return map[string]any{"text": "the start of the file", "error": nil,
				"segments": []map[string]any{{"start": 0, "end": 1, "text": "x"}}}
		}
	}
	useEndpoints(t, 0, w.srv.URL)
	j := newMapJournal()
	res, err := TranscribeByPathBatch(context.Background(),
		timedJobs(t, map[string]float64{"echoes": 40, "wrong": 40, "silent": 40}), BatchOptions{Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	if r := res["echoes"]; r.Error != "" || r.Text != "heard" {
		t.Errorf("echoes: %+v", r)
	}
	// The dispatcher turns a worker-class answer into a deferral ("worker_fault: no
	// answer ..."): the job is not answered, so the caller retries it later or
	// elsewhere. Either way nothing of the wrong-audio answer survives.
	for _, id := range []string{"wrong", "silent"} {
		r := res[id]
		if r.Error == "" || r.Text != "" || r.Segments != nil || r.SegmentsReported {
			t.Errorf("%s: result = %+v, want only a deferral error", id, r)
		}
		if got := PathErrorCode(r.Error); got != PathErrWorkerFault {
			t.Errorf("%s: PathErrorCode(%q) = %q, want %q", id, r.Error, got, PathErrWorkerFault)
		}
	}
	if j.len() != 1 {
		t.Errorf("journal holds %d entries, want 1 (only the answer that echoed its offset)", j.len())
	}
}

func TestTranscribeByPathBatch_MalformedSegmentsKeepTheTextAndSayWhy(t *testing.T) {
	w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	w.respond = func(key string, job map[string]any) map[string]any {
		switch key {
		case "backwards":
			return timedAnswer(job, []map[string]any{{"start": 3, "end": 2, "text": "Robin"}})
		case "notarray":
			return timedAnswer(job, "Year One")
		default: // "none": the field is absent (a backend with no timestamps)
			return timedAnswer(job, nil)
		}
	}
	useEndpoints(t, 0, w.srv.URL)
	res, err := TranscribeByPathBatch(context.Background(),
		timedJobs(t, map[string]float64{"backwards": 10, "notarray": 10, "none": 10}), BatchOptions{})
	if err != nil {
		t.Fatalf("a malformed segment list failed the whole batch: %v", err)
	}
	for id, wantProblem := range map[string]string{"backwards": "before start", "notarray": "not an array", "none": ""} {
		r := res[id]
		if r.Error != "" || r.Text != "heard" {
			t.Errorf("%s: the transcript was not kept: %+v", id, r)
		}
		if r.Segments != nil || r.SegmentsReported {
			t.Errorf("%s: unusable segments were returned: %+v", id, r)
		}
		if !strings.Contains(r.SegmentsProblem, wantProblem) || (wantProblem == "" && r.SegmentsProblem != "") {
			t.Errorf("%s: SegmentsProblem = %q, want %q", id, r.SegmentsProblem, wantProblem)
		}
	}
}

func TestTranscribeByPathBatch_ErrorAnswersCarryNoSegments(t *testing.T) {
	w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	w.respond = func(_ string, _ map[string]any) map[string]any {
		return map[string]any{"text": "", "error": "bad_request: offset_past_end",
			"segments": []map[string]any{{"start": 0, "end": 1, "text": "x"}}}
	}
	useEndpoints(t, 0, w.srv.URL)
	res, err := TranscribeByPathBatch(context.Background(), timedJobs(t, map[string]float64{"k": 9e5}), BatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := res["k"]
	if r.Error != "bad_request: offset_past_end" || r.Segments != nil || r.SegmentsReported {
		t.Errorf("result = %+v", r)
	}
	if PathErrorCode(r.Error) != PathErrBadRequest {
		t.Errorf("PathErrorCode = %q, want %q", PathErrorCode(r.Error), PathErrBadRequest)
	}
}

func TestTranscribeByPathBatch_SegmentsSurviveTheJournal(t *testing.T) {
	w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	w.respond = func(_ string, job map[string]any) map[string]any {
		return timedAnswer(job, []map[string]any{{"start": 0, "end": 2.5, "text": "Chapter One: The Court of Owls"}})
	}
	useEndpoints(t, 0, w.srv.URL)
	jobs := timedJobs(t, map[string]float64{"a": 12, "b": 99})
	j := newMapJournal()
	first, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	if j.len() != 2 || w.postCount() != 1 {
		t.Fatalf("journal=%d POSTs=%d, want 2 and 1", j.len(), w.postCount())
	}
	second, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	if w.postCount() != 1 {
		t.Errorf("the rerun reached the worker (%d POSTs); the journal should have served it", w.postCount())
	}
	for id, r := range first {
		if !r.SegmentsReported || len(r.Segments) != 1 {
			t.Fatalf("%s: first run lost its segments: %+v", id, r)
		}
		if !reflect.DeepEqual(second[id], r) {
			t.Errorf("%s: served from the journal %+v != first %+v", id, second[id], r)
		}
	}
}

func TestJournalResult_RoundTripsEverySegmentState(t *testing.T) {
	cases := map[string]BatchResult{
		"text only (an intro transcript)": {Text: "Year One"},
		"segments":                        {Text: "x", Segments: []Segment{segOwls, segYear}, SegmentsReported: true},
		"reported, no speech":             {Text: "x", Segments: []Segment{}, SegmentsReported: true},
		"segments and the clip length":    {Text: "x", Segments: []Segment{segOwls}, SegmentsReported: true, ClipSeconds: 4.25},
	}
	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			b, err := json.Marshal(journalResult{Text: want.Text, Segments: want.Segments, SegmentsReported: want.SegmentsReported, ClipSeconds: want.ClipSeconds})
			if err != nil {
				t.Fatal(err)
			}
			var jr journalResult
			if err := json.Unmarshal(b, &jr); err != nil {
				t.Fatal(err)
			}
			if got := jr.batchResult(); !reflect.DeepEqual(got, want) {
				t.Errorf("round trip = %#v, want %#v (stored %s)", got, want, b)
			}
		})
	}
	t.Run("an untimed entry is byte-for-byte what it always was", func(t *testing.T) {
		b, _ := json.Marshal(journalResult{Text: "Year One"})
		if string(b) != `{"text":"Year One"}` {
			t.Errorf("stored %s", b)
		}
	})
	t.Run("an entry written before segments existed decodes with none", func(t *testing.T) {
		var jr journalResult
		if err := json.Unmarshal([]byte(`{"text":"Year One"}`), &jr); err != nil {
			t.Fatal(err)
		}
		if got := jr.batchResult(); got.Segments != nil || got.SegmentsReported || got.Text != "Year One" {
			t.Errorf("got %+v", got)
		}
	})
}

// oldPathSignature is the journal key algorithm as it was before windows, written
// out independently of pathSignature so the test is not the code under test.
func oldPathSignature(t *testing.T, j PathJob) string {
	t.Helper()
	fi, err := os.Stat(j.Path)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	for _, part := range []string{j.Path, strconv.FormatInt(fi.Size(), 10), strconv.FormatInt(fi.ModTime().UnixNano(), 10), strconv.Itoa(j.Seconds)} {
		h.Write([]byte(strconv.Itoa(len(part))))
		h.Write([]byte{':'})
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// windowedPathSignature is oldPathSignature plus a window marker and offset.
func windowedPathSignature(t *testing.T, j PathJob, marker, offset string) string {
	t.Helper()
	fi, err := os.Stat(j.Path)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	for _, part := range []string{j.Path, strconv.FormatInt(fi.Size(), 10), strconv.FormatInt(fi.ModTime().UnixNano(), 10), strconv.Itoa(j.Seconds), marker, offset} {
		h.Write([]byte(strconv.Itoa(len(part))))
		h.Write([]byte{':'})
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestPathSignature_WindowsKeyApartAndUntimedKeysAreUnchanged(t *testing.T) {
	base := pathJobs(t, 1)["book-a"]
	untimed := pathSignature(base)
	if want := oldPathSignature(t, base); untimed != want {
		t.Fatalf("an untimed job's key changed: %s, want %s (every journalled intro transcript would be orphaned)", untimed, want)
	}
	at := func(off float64) string {
		j := base
		j.Window = &PathWindow{Offset: off}
		return pathSignature(j)
	}
	sigs := map[string]string{"untimed": untimed, "offset 0": at(0), "offset 30": at(30), "offset 30.5": at(30.5)}
	seen := map[string]string{}
	for name, s := range sigs {
		if s == "" {
			t.Fatalf("%s: empty signature", name)
		}
		if other, dup := seen[s]; dup {
			t.Errorf("%s and %s share a journal key", name, other)
		}
		seen[s] = name
	}
	// The timed key is pinned to its marker and version, written out independently of
	// pathSignature: bumping window/v1 is how a later fix to timed decoding retires
	// every timed journal entry, and it must not happen by accident.
	if want := windowedPathSignature(t, base, "window/v1", "30"); at(30) != want {
		t.Errorf("a timed job's key = %s, want the window/v1 key %s", at(30), want)
	}
	if at(30) == windowedPathSignature(t, base, "window", "30") {
		t.Error("the timed key must not equal the unversioned marker's key")
	}
	first, second := at(30), at(30)
	if first != second {
		t.Error("the same window must key the same")
	}
	long := base
	long.Seconds = 40
	long.Window = &PathWindow{Offset: 30}
	if pathSignature(long) == at(30) {
		t.Error("a different clip length at the same offset must key differently")
	}
}

func TestPathWindowsAvailable(t *testing.T) {
	t.Run("advertised", func(t *testing.T) {
		w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
		useEndpoints(t, 0, w.srv.URL)
		if ok, reason := PathWindowsAvailable(context.Background()); !ok {
			t.Fatalf("not available: %s", reason)
		}
	})
	t.Run("path pipeline without windows", func(t *testing.T) {
		w := newPathWorker(t, pathHealth(nil))
		useEndpoints(t, 0, w.srv.URL)
		ok, reason := PathWindowsAvailable(context.Background())
		if ok || !strings.Contains(reason, "path_windows") {
			t.Fatalf("ok=%v reason=%q", ok, reason)
		}
		if ok, _ := PathPipelineAvailable(context.Background()); !ok {
			t.Error("the plain path pipeline must stay available on that worker")
		}
	})
	t.Run("windows flag without the path pipeline", func(t *testing.T) {
		w := newPathWorker(t, map[string]any{"status": "ok", "model": "M", "batch_pipeline": true, "path_windows": true})
		useEndpoints(t, 0, w.srv.URL)
		if ok, _ := PathWindowsAvailable(context.Background()); ok {
			t.Fatal("path_windows alone is not the capability")
		}
	})
	t.Run("none configured", func(t *testing.T) {
		useEndpoints(t, 0)
		if ok, reason := PathWindowsAvailable(context.Background()); ok || reason == "" {
			t.Fatalf("ok=%v reason=%q", ok, reason)
		}
	})
	t.Run("a pool where only one worker has windows", func(t *testing.T) {
		old := newPathWorker(t, pathHealth(nil))
		cur := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
		useEndpoints(t, 0, old.srv.URL, cur.srv.URL)
		if ok, reason := PathWindowsAvailable(context.Background()); !ok {
			t.Fatalf("not available: %s", reason)
		}
	})
}

func TestParseLocalBatchOutput(t *testing.T) {
	out := []byte(`{
	  "a": {"text": "Year One", "error": null},
	  "b": {"text": "Chapter One", "segments": [{"start":0,"end":2.5,"text":"Chapter One: The Court of Owls"}], "error": null},
	  "c": {"text": "", "segments": [], "error": null},
	  "d": {"text": "x", "segments": [{"start":3,"end":2,"text":"Robin"}], "error": null},
	  "e": {"text": "", "error": "model exploded"}
	}`)
	got, err := parseLocalBatchOutput(out)
	if err != nil {
		t.Fatal(err)
	}
	if r := got["a"]; r.Text != "Year One" || r.Segments != nil || r.SegmentsReported {
		t.Errorf("a (an output from before segments existed): %+v", r)
	}
	if r := got["b"]; !r.SegmentsReported || !reflect.DeepEqual(r.Segments, []Segment{segOwls}) {
		t.Errorf("b: %+v", r)
	}
	if r := got["c"]; !r.SegmentsReported || r.Segments == nil || len(r.Segments) != 0 {
		t.Errorf("c: %+v", r)
	}
	if r := got["d"]; r.Text != "x" || r.Segments != nil || r.SegmentsReported || r.SegmentsProblem == "" {
		t.Errorf("d: a malformed list must keep the text and say why: %+v", r)
	}
	if r := got["e"]; r.Error != "model exploded" {
		t.Errorf("e: %+v", r)
	}
	if _, err := parseLocalBatchOutput([]byte("not json")); err == nil {
		t.Error("garbage output must be an error")
	}
}

// sendPathBatch is where the echo is checked, before the dispatcher rewrites a
// worker-class error into a deferral, so the verdict itself is pinned here.
func TestSendPathBatch_ATimedAnswerNeedsItsOffsetEchoed(t *testing.T) {
	w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	w.respond = func(key string, job map[string]any) map[string]any {
		switch key {
		case "echoes":
			return timedAnswer(job, []any{map[string]any{"start": 0, "end": 2.5, "text": "Year One"}})
		case "wrong":
			a := timedAnswer(job, []any{map[string]any{"start": 0, "end": 2.5, "text": "Year One"}})
			a["offset"] = 0.0
			return a
		case "untimed":
			return map[string]any{"text": "Year One", "error": nil}
		default: // "silent": no echo at all
			return map[string]any{"text": "the start of the file", "error": nil}
		}
	}
	chunk := []pathJobEntry{
		{id: "echoes", job: PathJob{Path: "/srv/library/a.m4b", Seconds: 20, Window: &PathWindow{Offset: 40}}},
		{id: "wrong", job: PathJob{Path: "/srv/library/b.m4b", Seconds: 20, Window: &PathWindow{Offset: 40}}},
		{id: "silent", job: PathJob{Path: "/srv/library/c.m4b", Seconds: 20, Window: &PathWindow{Offset: 40}}},
		{id: "untimed", job: PathJob{Path: "/srv/library/d.m4b", Seconds: 20}},
	}
	got, _, err := sendPathBatch(context.Background(), w.srv.Client(), w.srv.URL, chunk)
	if err != nil {
		t.Fatal(err)
	}
	if r := got["echoes"]; r.Error != "" || r.Text != "heard" || !r.SegmentsReported {
		t.Errorf("echoes: %+v", r)
	}
	for _, id := range []string{"wrong", "silent"} {
		r := got[id]
		if r.Error != errWindowNotApplied || r.Text != "" || r.Segments != nil || r.SegmentsReported {
			t.Errorf("%s: %+v, want only the error %q", id, r, errWindowNotApplied)
		}
		if PathErrorCode(r.Error) != PathErrWorkerMisconfigured {
			t.Errorf("%s: code %q", id, PathErrorCode(r.Error))
		}
	}
	// An untimed job never needs an echo.
	if r := got["untimed"]; r.Error != "" || r.Text != "Year One" {
		t.Errorf("untimed: %+v", r)
	}
}

// ── review of #5203: segments that contradict their text, the journal, clip length, offsets ──

func TestReconcileSegments(t *testing.T) {
	cases := []struct {
		name         string
		in           BatchResult
		wantReported bool
		wantProblem  bool
	}{
		{"empty list beside text is a worker that lost its segments", BatchResult{Text: "Year One", Segments: []Segment{}, SegmentsReported: true}, false, true},
		{"empty list beside blank text is no speech", BatchResult{Text: "  ", Segments: []Segment{}, SegmentsReported: true}, true, false},
		{"empty list beside no text is no speech", BatchResult{Segments: []Segment{}, SegmentsReported: true}, true, false},
		{"a non-empty list is left alone", BatchResult{Text: "Year One", Segments: []Segment{segYear}, SegmentsReported: true}, true, false},
		{"not reported stays not reported", BatchResult{Text: "Year One"}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := c.in
			reconcileSegments(&r)
			if r.SegmentsReported != c.wantReported || (r.SegmentsProblem != "") != c.wantProblem {
				t.Errorf("reported=%v problem=%q, want reported=%v problem=%v", r.SegmentsReported, r.SegmentsProblem, c.wantReported, c.wantProblem)
			}
			if c.wantProblem && r.Segments != nil {
				t.Errorf("segments kept next to a problem: %+v", r.Segments)
			}
			if r.Text != c.in.Text {
				t.Errorf("the text changed: %q", r.Text)
			}
		})
	}
}

func TestTranscribeByPathBatch_EmptySegmentsBesideTextAreAProblemAndNotJournalled(t *testing.T) {
	w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	w.respond = func(key string, job map[string]any) map[string]any {
		a := timedAnswer(job, []any{})
		if key == "silence" {
			a["text"] = ""
		}
		return a
	}
	useEndpoints(t, 0, w.srv.URL)
	jobs := timedJobs(t, map[string]float64{"lost": 10, "silence": 20})
	j := newMapJournal()
	res, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	if r := res["lost"]; r.SegmentsReported || r.Segments != nil || r.SegmentsProblem == "" || r.Text != "heard" {
		t.Errorf("lost: an empty list beside text was read as no speech: %+v", r)
	}
	if r := res["silence"]; !r.SegmentsReported || len(r.Segments) != 0 || r.SegmentsProblem != "" {
		t.Errorf("silence: a genuine no-speech window was refused: %+v", r)
	}
	if j.len() != 1 {
		t.Errorf("journal holds %d entries, want 1: the no-speech window (a reported answer), not the degraded one (pinning it would serve a lost list on every later run)", j.len())
	}
}

// A window the worker reports as silent is an answer, and a repeat run is served
// it from the journal instead of sending the same stretch to the pool again.
func TestTranscribeByPathBatch_ASilentWindowIsJournalledAndServedOnRepeat(t *testing.T) {
	w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	w.respond = func(key string, job map[string]any) map[string]any {
		a := timedAnswer(job, []any{})
		a["text"] = ""
		return a
	}
	useEndpoints(t, 0, w.srv.URL)
	jobs := timedJobs(t, map[string]float64{"silence": 20})
	j := newMapJournal()
	first, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	if j.len() != 1 || w.postCount() != 1 {
		t.Fatalf("journal=%d POSTs=%d, want 1 and 1", j.len(), w.postCount())
	}
	second, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	if w.postCount() != 1 {
		t.Fatalf("the repeat reached the worker (%d POSTs); the journal should have served the silent window", w.postCount())
	}
	r := second["silence"]
	if r.Error != "" || r.Text != "" || !r.SegmentsReported || r.Segments == nil || len(r.Segments) != 0 || !reflect.DeepEqual(r, first["silence"]) {
		t.Fatalf("served %+v, want the same reported no-speech result as the first run (%+v)", r, first["silence"])
	}
}

func TestTranscribeByPathBatch_ATimedResultWithoutSegmentsIsNotJournalled(t *testing.T) {
	w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	w.respond = func(key string, job map[string]any) map[string]any {
		switch key {
		case "malformed":
			return timedAnswer(job, []map[string]any{{"start": 3, "end": 2, "text": "Robin"}})
		case "absent":
			return timedAnswer(job, nil)
		default: // "good"
			return timedAnswer(job, []map[string]any{{"start": 0, "end": 2.5, "text": "Year One"}})
		}
	}
	useEndpoints(t, 0, w.srv.URL)
	jobs := timedJobs(t, map[string]float64{"malformed": 10, "absent": 20, "good": 30})
	j := newMapJournal()
	for run := 1; run <= 2; run++ {
		if _, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{Journal: j}); err != nil {
			t.Fatal(err)
		}
		if j.len() != 1 {
			t.Fatalf("run %d: journal holds %d entries, want only the result with segments", run, j.len())
		}
	}
	// The rerun re-asked the two degraded jobs and was served the good one.
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.requests) != 2 || len(w.requests[0]) != 3 || len(w.requests[1]) != 2 {
		t.Fatalf("requests = %v, want one with all 3 jobs and one with the 2 degraded", w.requests)
	}
	if _, good := w.requests[1]["good"]; good {
		t.Error("the journalled good job was sent again")
	}
}

func TestTranscribeByPathBatch_AnUntimedResultIsStillJournalledWithoutSegments(t *testing.T) {
	w := newPathWorker(t, pathHealth(nil))
	useEndpoints(t, 0, w.srv.URL)
	j := newMapJournal()
	if _, err := TranscribeByPathBatch(context.Background(), pathJobs(t, 2), BatchOptions{Journal: j}); err != nil {
		t.Fatal(err)
	}
	if j.len() != 2 {
		t.Errorf("journal holds %d entries, want 2: the segments rule is for timed jobs only", j.len())
	}
}

func TestTranscribeByPathBatch_ClipSecondsAreReturnedAndSurviveTheJournal(t *testing.T) {
	w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	w.respond = func(key string, job map[string]any) map[string]any {
		a := timedAnswer(job, []map[string]any{{"start": 0, "end": 2.5, "text": "Year One"}})
		switch key {
		case "short":
			a["clip_seconds"] = 4.25
		case "string":
			a["clip_seconds"] = "NaN"
		case "zero":
			a["clip_seconds"] = 0
		case "negative":
			a["clip_seconds"] = -3
		} // "absent": no clip_seconds (nothing known)
		return a
	}
	useEndpoints(t, 0, w.srv.URL)
	jobs := timedJobs(t, map[string]float64{"short": 900, "absent": 10, "string": 20, "zero": 30, "negative": 40})
	j := newMapJournal()
	first, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	if got := first["short"].ClipSeconds; got != 4.25 {
		t.Errorf("short: ClipSeconds = %v, want 4.25", got)
	}
	for _, id := range []string{"absent", "string", "zero", "negative"} {
		if r := first[id]; r.ClipSeconds != 0 || r.Error != "" {
			t.Errorf("%s: %+v, want ClipSeconds 0 (not reported) and the result kept", id, r)
		}
	}
	second, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	if got := second["short"].ClipSeconds; got != 4.25 {
		t.Errorf("short, served from the journal: ClipSeconds = %v, want 4.25", got)
	}
}

func TestRejectInvalidWindows(t *testing.T) {
	good := PathJob{Path: "/srv/library/a.m4b", Seconds: 20}
	jobs := map[string]PathJob{
		"untimed": good,
		"zero":    {Path: good.Path, Seconds: 20, Window: &PathWindow{Offset: 0}},
		"nan":     {Path: good.Path, Seconds: 20, Window: &PathWindow{Offset: math.NaN()}},
		"inf":     {Path: good.Path, Seconds: 20, Window: &PathWindow{Offset: math.Inf(1)}},
		"neginf":  {Path: good.Path, Seconds: 20, Window: &PathWindow{Offset: math.Inf(-1)}},
		"minus":   {Path: good.Path, Seconds: 20, Window: &PathWindow{Offset: -0.5}},
	}
	ok, rejected := rejectInvalidWindows(jobs)
	if len(ok) != 2 || ok["untimed"].Path == "" || ok["zero"].Window == nil {
		t.Errorf("sendable jobs = %v, want untimed and zero", ok)
	}
	for _, id := range []string{"nan", "inf", "neginf", "minus"} {
		r, bad := rejected[id]
		if !bad || r.Error != "bad_request: offset_invalid" || PathErrorCode(r.Error) != PathErrBadRequest {
			t.Errorf("%s: %+v, want bad_request: offset_invalid", id, r)
		}
	}
	if same, none := rejectInvalidWindows(map[string]PathJob{"untimed": good}); len(none) != 0 || len(same) != 1 {
		t.Errorf("nothing to reject, got %v and %v", same, none)
	}
}

func TestTranscribeByPathBatch_AnInvalidOffsetFailsThatJobAloneNotItsChunk(t *testing.T) {
	// json.Marshal refuses NaN and Inf, so an unvalidated one failed the whole chunk:
	// every job in it, the untimed ones included, as an endpoint failure.
	w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	w.respond = func(key string, job map[string]any) map[string]any {
		return timedAnswer(job, []map[string]any{{"start": 0, "end": 2.5, "text": "Year One"}})
	}
	useEndpoints(t, 0, w.srv.URL)
	files := pathJobs(t, 3)
	jobs := map[string]PathJob{
		"untimed": files["book-a"],
		"good":    {Path: files["book-b"].Path, Seconds: 20, Window: &PathWindow{Offset: 5}},
		"nan":     {Path: files["book-c"].Path, Seconds: 20, Window: &PathWindow{Offset: math.NaN()}},
	}
	res, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{})
	if err != nil {
		t.Fatalf("an invalid offset failed the whole request: %v", err)
	}
	if r := res["nan"]; r.Error != "bad_request: offset_invalid" || r.Text != "" {
		t.Errorf("nan: %+v", r)
	}
	for _, id := range []string{"untimed", "good"} {
		if r := res[id]; r.Error != "" || r.Text == "" {
			t.Errorf("%s: a neighbour of the invalid job was lost: %+v", id, r)
		}
	}
	if _, sent := w.jobsSeen()["nan"]; sent {
		t.Error("the invalid job reached the worker")
	}
}

func TestTranscribeByPathBatch_OnlyInvalidOffsetsAnswersWithoutAnyWorker(t *testing.T) {
	// No endpoint is configured: the answer must not depend on one.
	useEndpoints(t, 0)
	jobs := map[string]PathJob{"inf": {Path: "/srv/library/a.m4b", Seconds: 20, Window: &PathWindow{Offset: math.Inf(1)}}}
	res, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{})
	if err != nil {
		t.Fatalf("err = %v, want the per-job answer alone", err)
	}
	if r := res["inf"]; r.Error != "bad_request: offset_invalid" {
		t.Errorf("inf: %+v", r)
	}
}

func TestClipSecondsOf(t *testing.T) {
	for raw, want := range map[string]float64{
		``: 0, `null`: 0, `4.25`: 4.25, `10`: 10, `0`: 0, `-3`: 0, `"NaN"`: 0, `"4.25"`: 0, `true`: 0, `{}`: 0, `[]`: 0, `1e999`: 0,
	} {
		if got := clipSecondsOf(json.RawMessage(raw)); got != want {
			t.Errorf("clipSecondsOf(%q) = %v, want %v", raw, got, want)
		}
	}
}
