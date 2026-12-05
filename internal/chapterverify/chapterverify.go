// file: internal/chapterverify/chapterverify.go
// version: 1.0.0
// guid: 2b8d4f60-a1c3-4e75-9d08-5f6e3a7c1b92
// last-edited: 2026-12-03

// Package chapterverify is the pure core of the transcript check on chapter
// boundaries (docs/plans/2026-12-01-single-m4b-chapters-and-disk-reclaim.md,
// section 8a, step C2): given a proposed chapter set, decide whether the
// narration actually announces a chapter at each boundary.
//
// It holds the four pieces that need no audio and no network:
//
//   - PlanWindows: which short stretches of the book to transcribe (about 20 s
//     starting 5 s before each proposed boundary, merged where they overlap), so
//     the worker decodes chapters x 20 s of audio and never a whole book.
//   - MatchChapters: whether the transcript of each boundary's window announces
//     a chapter ("Chapter seven", "Part II", "Prologue", or the provider's
//     chapter title), and how far from the proposed boundary it did. It takes
//     the whole set, because one spoken announcement belongs to one boundary:
//     it is given to the boundary nearest to it.
//   - Judge: per-boundary results to a pass or a refusal, and a suggested shift
//     when the whole set is consistently off by the same amount.
//   - DetectChapters: the `detected` source, chapters built from silence gaps
//     that a transcript window confirms as announcements.
//
// Nothing here decodes audio, calls a worker, reads a store or logs. The job
// that extracts the windows and calls the worker is a separate step; it feeds
// this package Transcripts and acts on the verdict.
//
// # Time
//
// Every time is in seconds. Chapter.StartSec, Window and Gap are on the book's
// timeline. Segment times are relative to the START OF THE CLIP the transcript
// came from (a worker transcribes an extracted clip, not the book), and
// Transcript.Window says where on the book's timeline that clip began.
//
// # What a match is evidence of
//
// A confirmed boundary means the narrator announces a chapter within a few
// seconds of it. It does not prove the chapter's number or title is right: it
// proves a chapter begins about here. A set whose boundaries all fall in the
// middle of narration fails, which is the case the total-duration check in
// section 3.3 of the plan cannot see.
package chapterverify

import (
	"errors"
	"fmt"
	"math"
	"sort"
)

// Chapter is one proposed chapter: where it starts on the book's timeline and
// the title the source gave it (which may be empty or generic).
type Chapter struct {
	StartSec float64
	Title    string
}

// Segment is one stretch of recognised speech. Start and End are seconds from
// the start of the clip the transcript was made from.
//
// The transcription worker protocol does not return segments yet (it returns
// the text of a whole clip), so nothing in internal/transcribe defines this
// type; the job that wires this package in has to get timestamped segments
// from the worker, and Segment is the shape it must produce.
type Segment struct {
	Start, End float64
	Text       string
}

// Window is a stretch of the book's timeline to transcribe. Boundaries lists
// the indexes of the chapters (or gaps) whose boundary falls inside it; a
// merged window carries several. PlanGapWindows uses StartOfBook (-1) for the
// implicit boundary at the start of the book.
type Window struct {
	StartSec, EndSec float64
	Boundaries       []int
}

// Transcript is the recognised speech of one Window.
type Transcript struct {
	Window   Window
	Segments []Segment
}

// absSegment is a Segment on the book's timeline.
type absSegment struct {
	start, end float64
	text       string
}

// segmentSlackSec is how far past the end of its window a segment may finish:
// a decoder pads a clip by a fraction of a second, and a recogniser's last
// word can end on the padding. A segment further out than this is not
// clip-relative, which is the mistake the check exists to catch.
const segmentSlackSec = 1.0

type span struct{ start, end float64 }

// pool is the transcripts of one run on the book's timeline, validated and
// sorted. Matching and detection both read it, so a transcript is checked once
// and the same segment index means the same speech to every boundary.
type pool struct {
	segs    []absSegment
	windows []span
	// continued[i] is true when segs[i] carries the number of a heading whose
	// keyword ended segs[i-1] ("Chapter" then "seven."). It is read as part of
	// that heading and is not an announcement of its own.
	continued []bool
}

// newPool places every transcript's segments on the book's timeline.
//
// It is an error for a window or a segment to be malformed, and in particular
// for a segment to lie outside [0, window length + segmentSlackSec]: segment
// times are relative to the clip, and a caller that passes book-absolute times
// would otherwise see every boundary come back as "no speech" with nothing to
// say why. Two transcripts whose windows overlap are also an error: the same
// audio transcribed twice (a retry, say) would give one spoken heading two
// identities, and one announcement could then confirm two boundaries.
func newPool(transcripts []Transcript) (*pool, error) {
	p := &pool{}
	for ti, t := range transcripts {
		w := t.Window
		if !finite(w.StartSec, w.EndSec) || w.StartSec < 0 || w.EndSec < w.StartSec {
			return nil, fmt.Errorf("chapterverify: transcript %d has an invalid window [%v, %v]", ti, w.StartSec, w.EndSec)
		}
		length := w.EndSec - w.StartSec
		for si, sg := range t.Segments {
			if !finite(sg.Start, sg.End) || sg.Start < 0 || sg.End < sg.Start || sg.End > length+segmentSlackSec {
				return nil, fmt.Errorf("chapterverify: transcript %d segment %d [%v, %v] is outside its %v s window: segment times are relative to the start of the clip, not the book",
					ti, si, sg.Start, sg.End, length)
			}
			p.segs = append(p.segs, absSegment{start: w.StartSec + sg.Start, end: w.StartSec + sg.End, text: sg.Text})
		}
		p.windows = append(p.windows, span{w.StartSec, w.EndSec})
	}
	sorted := append([]span(nil), p.windows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].start < sorted[j].start })
	for i := 1; i < len(sorted); i++ {
		if sorted[i].start < sorted[i-1].end {
			return nil, fmt.Errorf("chapterverify: two transcripts cover overlapping stretches of the book ([%v, %v] and [%v, %v]); transcribe each stretch once",
				sorted[i-1].start, sorted[i-1].end, sorted[i].start, sorted[i].end)
		}
	}
	sort.SliceStable(p.segs, func(i, j int) bool { return p.segs[i].start < p.segs[j].start })

	p.continued = make([]bool, len(p.segs))
	for i, s := range p.segs {
		for _, sen := range splitSentences(s.text) {
			start := skipLead(s.text, sen.start, sen.end)
			if start >= sen.end {
				continue
			}
			if h, ok := readHeading(p.segs, i, start); ok && h.last > i {
				p.continued[h.last] = true
			}
		}
	}
	return p, nil
}

func finite(vals ...float64) bool {
	for _, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

var errNoDuration = errors.New("chapterverify: total duration must be a positive, finite number of seconds")

func checkTotal(totalSec float64) error {
	if !finite(totalSec) || totalSec <= 0 {
		return fmt.Errorf("%w (got %v)", errNoDuration, totalSec)
	}
	return nil
}
