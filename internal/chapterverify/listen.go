// file: internal/chapterverify/listen.go
// guid: 1cb4b219-e1f6-43f1-9e57-c3c8fb873423

package chapterverify

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
)

// Listener finds chapters in the audio itself, for a book with no usable list:
// the worker says where the file is silent (FindGaps), and a silence becomes a
// chapter when the narrator announces one after it (Detect). Like Verifier it
// decodes nothing here and writes nothing.
type Listener struct {
	Transcribe Transcriber
	Journal    transcribe.ResultJournal
	Cfg        ListenConfig
}

// ListenConfig tunes a Listener. The starting values are guesses to be set from
// a library sample; the announcement, not the silence, is what makes a chapter,
// so a probe that finds too many silences costs windows and not wrong chapters.
type ListenConfig struct {
	Probe transcribe.SilenceProbe
	// MaxGaps is the most silences listened behind, the longest ones first: a
	// slow reader pauses hundreds of times.
	MaxGaps int
	Plan    PlanConfig
	Detect  DetectConfig
}

// DefaultListenConfig looks for 1.5 s below -35 dB and hears 14 s around the end
// of each.
func DefaultListenConfig() ListenConfig {
	return ListenConfig{
		Probe:   transcribe.SilenceProbe{NoiseDB: -35, MinSec: 1.5},
		MaxGaps: 400,
		Plan:    PlanConfig{LeadSec: 2, LengthSec: 14},
		Detect:  DefaultDetectConfig(),
	}
}

const (
	// probeOverlapSec is how much two neighbouring probes share, so a silence on
	// their border is whole in one of them. It must exceed the probe's MinSec.
	probeOverlapSec = 10
	probeStrideSec  = maxClipSec - probeOverlapSec
	// probeShortSec is how much shorter than asked a probed stretch may be before
	// the stored duration is taken to be wrong.
	probeShortSec = 2.0
	// gapJoinSec joins the two halves of a silence measured by two probes, whose
	// cuts land a codec frame apart.
	gapJoinSec = 0.1
)

// Heard is the cost and the trouble of one step of listening. Cause is empty
// when the step was answered; otherwise nothing is known about the book.
type Heard struct {
	Windows  int
	AudioSec int
	Cause    Cause
	Detail   string
	Err      error
}

// ProbeJobs are the silence probes that cover b's file, the last one ending with
// it, and their keys in time order.
func (l Listener) ProbeJobs(b Book) (jobs map[string]transcribe.PathJob, order []string) {
	jobs = map[string]transcribe.PathJob{}
	probe := l.Cfg.Probe
	for off := 0.0; ; off += probeStrideSec {
		key := fmt.Sprintf("%s#s%d", b.ID, len(order))
		order = append(order, key)
		left := b.DurationSec - off
		jobs[key] = transcribe.PathJob{
			Path:    b.Path,
			Seconds: min(max(int(math.Ceil(left)), 1), maxClipSec),
			Window:  &transcribe.PathWindow{Offset: off, Silence: &probe},
		}
		if left <= maxClipSec {
			return jobs, order
		}
	}
}

// FindGaps asks the worker where b's file is silent and returns the stretches on
// the book's timeline, in order. The error is a cancelled context or a book that
// cannot be probed.
func (l Listener) FindGaps(ctx context.Context, b Book) ([]Gap, Heard, error) {
	if l.Transcribe == nil {
		return nil, Heard{}, errors.New("chapterverify: no transcriber")
	}
	if err := checkTotal(b.DurationSec); err != nil {
		return nil, Heard{}, err
	}
	if l.Cfg.Probe.MinSec > probeOverlapSec {
		return nil, Heard{}, fmt.Errorf("chapterverify: a silence of %v s does not fit the %d s two probes share", l.Cfg.Probe.MinSec, probeOverlapSec)
	}
	jobs, order := l.ProbeJobs(b)
	h := Heard{Windows: len(order), AudioSec: int(math.Ceil(b.DurationSec))}
	answers, err := l.Transcribe(ctx, jobs, transcribe.BatchOptions{Journal: l.Journal})
	if ctx.Err() != nil {
		return nil, h, ctx.Err()
	}
	if err != nil {
		h.Cause, h.Detail, h.Err = CauseWorkerUnavailable, "the worker pool did not answer the silence probes; ask again later", err
		return nil, h, nil
	}
	problems := map[Cause][]string{}
	note := func(c Cause, detail string) { problems[c] = append(problems[c], detail) }
	var gaps []Gap
	for _, key := range order {
		job := jobs[key]
		r, ok := answers[key]
		off := job.Window.Offset
		asked := math.Min(float64(job.Seconds), b.DurationSec-off)
		switch {
		case !ok:
			note(CauseMissingResult, "no answer for a stretch")
			continue
		case r.Error != "":
			note(classifyWindowError(r.Error))
			continue
		case r.Silences == nil:
			note(CauseSegmentsUnusable, "the worker did not report silences")
			continue
		case r.ClipSeconds > 0 && r.ClipSeconds < asked-probeShortSec:
			note(CauseStaleDuration, "the file ends before its stored duration")
			continue
		}
		for _, s := range r.Silences {
			g := Gap{StartSec: off + s.Start, EndSec: math.Min(off+s.End, b.DurationSec)}
			if n := len(gaps); n > 0 && g.StartSec <= gaps[n-1].EndSec+gapJoinSec {
				gaps[n-1].EndSec = math.Max(gaps[n-1].EndSec, g.EndSec)
			} else if g.EndSec > g.StartSec {
				gaps = append(gaps, g)
			}
		}
	}
	if c, detail, bad := summarise(problems, len(order)); bad {
		h.Cause, h.Detail = c, detail
		return nil, h, nil
	}
	return gaps, h, nil
}

// SilenceSupport counts the chapter starts that fall in a silence, or within
// toleranceSec of one. The first chapter is not counted: it starts the book.
//
// It is the evidence for a list whose narrator announces nothing. A list of
// another recording of the same length would land on pauses only by chance: with
// a pause every two minutes and 1 s of tolerance, about one start in thirty.
func SilenceSupport(chapters []Chapter, gaps []Gap, toleranceSec float64) (matched, total int) {
	for i, c := range chapters {
		if i == 0 {
			continue
		}
		total++
		k := sort.Search(len(gaps), func(k int) bool { return gaps[k].EndSec+toleranceSec >= c.StartSec })
		if k < len(gaps) && gaps[k].StartSec-toleranceSec <= c.StartSec {
			matched++
		}
	}
	return matched, total
}

// Detect listens after b's silences and returns what the narration announces. A
// Heard with a Cause means the worker did not hear the book; DetectedSet judges
// what it did hear. dropped is how many silences were over MaxGaps.
func (l Listener) Detect(ctx context.Context, b Book, gaps []Gap) (det Detection, dropped int, h Heard, err error) {
	if l.Transcribe == nil {
		return det, 0, h, errors.New("chapterverify: no transcriber")
	}
	if n := len(gaps) - l.Cfg.MaxGaps; n > 0 {
		dropped = n
		gaps = append([]Gap(nil), gaps...)
		sort.SliceStable(gaps, func(i, j int) bool {
			return gaps[i].EndSec-gaps[i].StartSec > gaps[j].EndSec-gaps[j].StartSec
		})
		gaps = gaps[:l.Cfg.MaxGaps]
		sort.Slice(gaps, func(i, j int) bool { return gaps[i].StartSec < gaps[j].StartSec })
	}
	wins, err := PlanGapWindows(gaps, b.DurationSec, l.Cfg.Plan)
	if err != nil {
		return det, dropped, h, err
	}
	pl := plannedFor(b, "g", splitWindows(wins))
	h.Windows, h.AudioSec = len(pl.Order), pl.AudioSec()
	answers, terr := l.Transcribe(ctx, pl.Jobs, transcribe.BatchOptions{Journal: l.Journal})
	if ctx.Err() != nil {
		return det, dropped, h, ctx.Err()
	}
	if terr != nil {
		h.Cause, h.Detail, h.Err = CauseWorkerUnavailable, "the whisper pool did not answer the batch; ask again later", terr
		return det, dropped, h, nil
	}
	transcripts, _, problems := pl.collect(answers)
	if c, detail, bad := summarise(problems, len(pl.Order)); bad {
		h.Cause, h.Detail = c, detail
		return det, dropped, h, nil
	}
	silent := 0
	for _, t := range transcripts {
		if len(t.Segments) == 0 {
			silent++
		}
	}
	if silent*2 > len(transcripts) {
		// A worker that heard nothing, not a narrator who said nothing.
		h.Cause, h.Detail = CauseNoSpeech, fmt.Sprintf("no speech was recognised in %d of %d windows", silent, len(transcripts))
		return det, dropped, h, nil
	}
	det, derr := DetectChapters(gaps, transcripts, b.DurationSec, l.Cfg.Detect)
	if derr != nil {
		h.Cause, h.Detail = CauseSegmentsUnusable, derr.Error()
	}
	return det, dropped, h, nil
}

// Reasons DetectedSet refuses what was heard.
const (
	RefuseNoAnnouncements = "no_announcements"
	RefuseNumbering       = "numbering_gaps"
	RefuseUncovered       = "uncovered_stretch"
)

const (
	// detectedMinNumbered is the fewest numbered headings that are a chapter
	// list: "part of him" after a pause can pass for one, a counted run cannot.
	detectedMinNumbered = 3
	// detectedMaxWrong is the share of the numbering that may be missing or out of
	// order: a heading the recogniser garbled, a pause too short to be found.
	detectedMaxWrong = 0.1
	// A stretch with no heading is a hole in the list when it is this many times
	// the usual chapter and longer than detectedHoleSec.
	detectedHoleFactor = 4
	detectedHoleSec    = 3600.0
	// detectedOpeningSec is the least time before the first heading that is a
	// chapter of its own (credits, a foreword) rather than part of the first.
	detectedOpeningSec = 60.0
)

// DetectedSet is the chapter list in what was heard, covering the book from 0 s,
// or an *AlignError saying why it is not one. The narrator's own numbering is the
// check: 1, 2, 3 with at most a tenth missing or out of order, starting again at
// 1 where a part or a bonus book does. A heading that is out of order is left out.
func DetectedSet(det Detection, durationSec float64) ([]Chapter, error) {
	counts := map[string]int{}
	keyword := ""
	for _, c := range det.Chapters {
		if ev := c.Evidence; ev.HasNumber {
			if counts[ev.Keyword]++; keyword == "" || counts[ev.Keyword] > counts[keyword] {
				keyword = ev.Keyword
			}
		}
	}
	if n := counts[keyword]; n < detectedMinNumbered {
		return nil, &AlignError{Reason: RefuseNoAnnouncements, Detail: fmt.Sprintf("%d numbered chapter headings were heard, and a list needs %d", n, detectedMinNumbered)}
	}
	var out []Chapter
	last, missing, disorder, inOrder := 0, 0, 0, 0
	for _, c := range det.Chapters {
		if ev := c.Evidence; ev.HasNumber && ev.Keyword == keyword {
			if ev.Number <= last && ev.Number != 1 || ev.Number == last {
				disorder++
				continue
			}
			if ev.Number == 1 {
				last = 0
			}
			missing += ev.Number - last - 1
			last = ev.Number
			inOrder++
		}
		out = append(out, c.Chapter)
	}
	if wrong, all := missing+disorder, inOrder+missing+disorder; float64(wrong) > detectedMaxWrong*float64(all) {
		return nil, &AlignError{Reason: RefuseNumbering, Detail: fmt.Sprintf("%d numbered headings were heard in order, with %d numbers missing and %d out of order", inOrder, missing, disorder)}
	}
	if out[0].StartSec >= detectedOpeningSec {
		out = append([]Chapter{{Title: "Opening"}}, out...)
	}
	out[0].StartSec = 0

	lengths := make([]float64, len(out))
	for i, c := range out {
		end := durationSec
		if i+1 < len(out) {
			end = out[i+1].StartSec
		}
		lengths[i] = end - c.StartSec
	}
	sorted := append([]float64(nil), lengths...)
	sort.Float64s(sorted)
	limit := math.Max(detectedHoleFactor*sorted[len(sorted)/2], detectedHoleSec)
	for i, n := range lengths {
		if n > limit {
			return nil, &AlignError{Reason: RefuseUncovered, Detail: fmt.Sprintf("no heading was heard for %.0f minutes after %q", n/60, out[i].Title)}
		}
	}
	return out, nil
}
