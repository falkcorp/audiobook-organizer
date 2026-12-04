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
//   - MatchBoundary / MatchChapters: whether the transcript of a boundary's
//     window announces a chapter ("Chapter seven", "Part II", "Prologue", or the
//     provider's chapter title), and how far from the proposed boundary it did.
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
// merged window carries several.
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

func (t Transcript) absolute() []absSegment {
	out := make([]absSegment, 0, len(t.Segments))
	for _, s := range t.Segments {
		out = append(out, absSegment{
			start: t.Window.StartSec + s.Start,
			end:   t.Window.StartSec + s.End,
			text:  s.Text,
		})
	}
	return out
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
