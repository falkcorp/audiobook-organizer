// file: internal/chapterverify/listen_test.go
// guid: 308d822e-ab21-4d5a-b61d-de7bf4412fb7

package chapterverify

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
)

// audioBook is a synthetic file: where it is silent and what is said in it.
type audioBook struct {
	silent []Gap
	says   []announce
	jobs   int
	fail   func(key string, j transcribe.PathJob) *transcribe.BatchResult
}

func (a *audioBook) transcribe(_ context.Context, jobs map[string]transcribe.PathJob, _ transcribe.BatchOptions) (map[string]transcribe.BatchResult, error) {
	a.jobs += len(jobs)
	out := map[string]transcribe.BatchResult{}
	for key, j := range jobs {
		if a.fail != nil {
			if r := a.fail(key, j); r != nil {
				out[key] = *r
				continue
			}
		}
		from, to := j.Window.Offset, j.Window.Offset+float64(j.Seconds)
		if p := j.Window.Silence; p != nil {
			r := transcribe.BatchResult{Silences: []transcribe.Silence{}, ClipSeconds: to - from}
			for _, g := range a.silent {
				s, e := math.Max(g.StartSec, from), math.Min(g.EndSec, to)
				if e-s >= p.MinSec {
					r.Silences = append(r.Silences, transcribe.Silence{Start: s - from, End: e - from})
				}
			}
			out[key] = r
			continue
		}
		r := transcribe.BatchResult{SegmentsReported: true, ClipSeconds: to - from}
		for _, s := range render([]Window{{StartSec: from, EndSec: to}}, a.says)[0].Segments {
			r.Segments = append(r.Segments, transcribe.Segment(s))
		}
		out[key] = r
	}
	return out, nil
}

// numberedBook announces the given chapter numbers, one every 900 s from 0 s,
// each after 3 s of silence, with a pause in the narration half way.
func numberedBook(numbers ...int) (*audioBook, Book) {
	a := &audioBook{}
	for i, n := range numbers {
		at := 900 * float64(i)
		if i > 0 {
			a.silent = append(a.silent, Gap{at - 3, at})
		}
		a.says = append(a.says, announce{at: at + 0.5, text: fmt.Sprintf("Chapter %s.", spelled(n, "-"))}, narration(at+4))
		a.silent = append(a.silent, Gap{at + 450, at + 452})
		a.says = append(a.says, narration(at+452.5))
	}
	return a, Book{ID: "gotham", Path: "/lib/The Long Halloween.m4b", DurationSec: 900 * float64(len(numbers))}
}

func listen(t *testing.T, a *audioBook, b Book) ([]Chapter, error) {
	t.Helper()
	l := Listener{Transcribe: a.transcribe, Cfg: DefaultListenConfig()}
	gaps, h, err := l.FindGaps(context.Background(), b)
	if err != nil || h.Cause != "" {
		t.Fatalf("FindGaps: %+v %v", h, err)
	}
	if len(gaps) != len(a.silent) {
		t.Fatalf("found %d silences, want %d: %v", len(gaps), len(a.silent), gaps)
	}
	det, _, h, err := l.Detect(context.Background(), b, gaps)
	if err != nil || h.Cause != "" {
		t.Fatalf("Detect: %+v %v", h, err)
	}
	return DetectedSet(det, b.DurationSec)
}

func TestListen_AnAnnouncedBookGetsItsChapters(t *testing.T) {
	a, b := numberedBook(1, 2, 3, 4, 5)
	got, err := listen(t, a, b)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("chapters = %+v", got)
	}
	for i, c := range got {
		if want := fmt.Sprintf("Chapter %d", i+1); c.Title != want || math.Abs(c.StartSec-900*float64(i)) > 0.01 {
			t.Errorf("chapter %d = %+v, want %s at %d s", i, c, want, 900*i)
		}
	}
}

func TestListen_ASilenceAcrossTwoProbesIsOneGap(t *testing.T) {
	// 590 s is where the second probe starts and 600 s where the first ends.
	a := &audioBook{silent: []Gap{{588, 604}, {1179, 1181}}}
	l := Listener{Transcribe: a.transcribe, Cfg: DefaultListenConfig()}
	gaps, h, err := l.FindGaps(context.Background(), Book{ID: "b", Path: "/x", DurationSec: 1500.5})
	if err != nil || len(gaps) != 2 || gaps[0] != (Gap{588, 604}) || gaps[1] != (Gap{1179, 1181}) || h.Windows != 3 {
		t.Fatalf("gaps=%v heard=%+v err=%v", gaps, h, err)
	}
}

func TestListen_ProbesCoverTheFileAndNothingPastIt(t *testing.T) {
	for _, d := range []float64{0.4, 599, 600, 600.2, 1190, 1190.5, 36000} {
		l := Listener{Cfg: DefaultListenConfig()}
		jobs, order := l.ProbeJobs(Book{ID: "b", DurationSec: d})
		covered := 0.0
		for _, k := range order {
			j := jobs[k]
			if j.Window.Offset > covered || j.Window.Offset >= d || j.Seconds < 1 || j.Seconds > maxClipSec {
				t.Errorf("%v s: probe %+v at %v leaves a hole or is out of range", d, j, j.Window.Offset)
			}
			covered = j.Window.Offset + float64(j.Seconds)
		}
		if covered < d || covered >= d+1 {
			t.Errorf("%v s: probes end at %v", d, covered)
		}
	}
}

func TestListen_TroubleSaysNothingAboutTheBook(t *testing.T) {
	a, b := numberedBook(1, 2, 3, 4)
	cases := map[string]struct {
		answer transcribe.BatchResult
		want   Cause
	}{
		"worker without an answer": {transcribe.BatchResult{Error: "worker_fault: no answer"}, CauseWorkerUnavailable},
		"unreadable stretch":       {transcribe.BatchResult{Error: "ffmpeg_error: invalid_data"}, CauseWindowFailed},
		"past the end":             {transcribe.BatchResult{Error: "bad_request: offset_past_end"}, CauseStaleDuration},
		"short file":               {transcribe.BatchResult{Silences: []transcribe.Silence{}, ClipSeconds: 20}, CauseStaleDuration},
		"no silences reported":     {transcribe.BatchResult{Text: "Chapter One"}, CauseSegmentsUnusable},
	}
	for name, c := range cases {
		a.fail = func(key string, _ transcribe.PathJob) *transcribe.BatchResult {
			if key == "gotham#s2" {
				return &c.answer
			}
			return nil
		}
		l := Listener{Transcribe: a.transcribe, Cfg: DefaultListenConfig()}
		if gaps, h, err := l.FindGaps(context.Background(), b); err != nil || gaps != nil || h.Cause != c.want {
			t.Errorf("%s: gaps=%v heard=%+v err=%v", name, gaps, h, err)
		}
	}

	// A recogniser that hears nothing is not a narrator who announces nothing.
	a.fail = nil
	a.says = nil
	l := Listener{Transcribe: a.transcribe, Cfg: DefaultListenConfig()}
	if _, _, h, err := l.Detect(context.Background(), b, a.silent); err != nil || h.Cause != CauseNoSpeech {
		t.Errorf("silent worker: %+v %v", h, err)
	}
}

func TestListen_OnlyTheLongestSilencesAreListenedBehind(t *testing.T) {
	a, b := numberedBook(1, 2, 3, 4, 5)
	cfg := DefaultListenConfig()
	cfg.MaxGaps = 4 // the four 3 s ones, not the 2 s pauses
	l := Listener{Transcribe: a.transcribe, Cfg: cfg}
	det, dropped, _, err := l.Detect(context.Background(), b, a.silent)
	if err != nil || dropped != 5 || len(det.Chapters) != 5 {
		t.Fatalf("dropped=%d chapters=%d err=%v", dropped, len(det.Chapters), err)
	}
}

func TestDetectedSet(t *testing.T) {
	head := func(at float64, keyword string, n int) DetectedChapter {
		ev := Evidence{Keyword: keyword, Number: n, HasNumber: n > 0}
		return DetectedChapter{Chapter: Chapter{StartSec: at, Title: announcementTitle(ev)}, Evidence: ev}
	}
	run := func(from float64, numbers ...int) (out []DetectedChapter) {
		for i, n := range numbers {
			out = append(out, head(from+900*float64(i), "chapter", n))
		}
		return out
	}
	many := func(skip int) (out []DetectedChapter) {
		for n := 1; n <= 20; n++ {
			if n != skip {
				out = append(out, head(900*float64(n-1), "chapter", n))
			}
		}
		return out
	}
	cases := []struct {
		name     string
		heard    []DetectedChapter
		duration float64
		want     int
		refused  string
	}{
		{"prologue and three", append([]DetectedChapter{head(5, "prologue", 0)}, run(900, 1, 2, 3)...), 3600, 4, ""},
		{"an opening before the first heading", run(120, 1, 2, 3), 2820, 4, ""},
		{"a bonus book starts at one again", run(0, 1, 2, 3, 4, 1, 2, 3), 6300, 7, ""},
		{"parts only", []DetectedChapter{head(0, "part", 1), head(3000, "part", 2), head(6000, "part", 3)}, 9000, 3, ""},
		{"one of twenty missed", many(7), 18000, 19, ""},
		{"nothing", nil, 9000, 0, RefuseNoAnnouncements},
		{"two headings", run(0, 1, 2), 1800, 0, RefuseNoAnnouncements},
		{"unnumbered only", []DetectedChapter{head(0, "prologue", 0), head(900, "interlude", 0), head(1800, "epilogue", 0)}, 2700, 0, RefuseNoAnnouncements},
		{"half missing", run(0, 1, 3, 5, 7), 3600, 0, RefuseNumbering},
		{"a number from the story", run(0, 1, 2, 40, 3, 4), 4500, 0, RefuseNumbering},
		{"the second half was not heard", run(0, 1, 2, 3, 4), 12000, 0, RefuseUncovered},
	}
	for _, c := range cases {
		got, err := DetectedSet(Detection{Chapters: c.heard}, c.duration)
		var refused *AlignError
		switch {
		case c.refused != "":
			if !errors.As(err, &refused) || refused.Reason != c.refused {
				t.Errorf("%s: err=%v, want %s", c.name, err, c.refused)
			}
		case err != nil || len(got) != c.want || got[0].StartSec != 0:
			t.Errorf("%s: %+v err=%v, want %d chapters from 0 s", c.name, got, err, c.want)
		}
	}
	// A heading out of order is left out of a list that is otherwise whole.
	heard := append(many(0), head(18000, "chapter", 12))
	if got, err := DetectedSet(Detection{Chapters: heard}, 18900); err != nil || len(got) != 20 {
		t.Errorf("one stray heading: %d chapters, err=%v", len(got), err)
	}
}

func TestSilenceSupport(t *testing.T) {
	gaps := []Gap{{97, 100}, {397, 400}, {697, 700}}
	at := func(starts ...float64) (out []Chapter) {
		for _, s := range starts {
			out = append(out, Chapter{StartSec: s})
		}
		return out
	}
	for _, c := range []struct {
		chapters       []Chapter
		matched, total int
	}{
		{at(0, 100, 398.5, 700.9), 3, 3},
		{at(0, 96.2, 402, 550), 1, 3},
		{at(0), 0, 0},
		{nil, 0, 0},
	} {
		if m, n := SilenceSupport(c.chapters, gaps, 1); m != c.matched || n != c.total {
			t.Errorf("%v: %d of %d, want %d of %d", c.chapters, m, n, c.matched, c.total)
		}
	}
}
