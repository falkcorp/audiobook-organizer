// file: internal/chapterverify/align.go
// guid: 672831b7-23b2-495b-a365-eca343d238ec

package chapterverify

import (
	"fmt"
	"math"
	"strings"
)

// Listed is a provider's chapter list on the timeline of the provider's own
// recording: RuntimeSec long, with the store's jingle taking IntroSec at the
// start and OutroSec at the end.
type Listed struct {
	RuntimeSec, IntroSec, OutroSec float64
	Chapters                       []Chapter
}

// Alignment is which parts of the provider's recording the file still has.
type Alignment string

const (
	AlignAsGiven      Alignment = "as_given"
	AlignNoIntro      Alignment = "no_intro"
	AlignNoOutro      Alignment = "no_outro"
	AlignNoIntroOutro Alignment = "no_intro_outro"
)

// Aligned is a provider list placed on the file's timeline.
type Aligned struct {
	Alignment Alignment
	// DiffSec is how much longer the provider's recording is than the file under
	// Alignment (negative: shorter). It is set on a refusal too.
	DiffSec  float64
	Chapters []Chapter
}

// Reasons AlignListed refuses a list.
const (
	RefuseRuntime = "runtime_mismatch"
	RefuseList    = "invalid_list"
)

// AlignError is a refused list: the short reason that is recorded, and why.
type AlignError struct{ Reason, Detail string }

func (e *AlignError) Error() string { return e.Reason + ": " + e.Detail }

// minListedChapterSec is the shortest chapter a list may have (plan section 3.3).
const minListedChapterSec = 1

// AlignListed places a provider's list on a file durationSec long, or refuses it
// with an *AlignError (plan section 3.3). A list made for another edition is
// refused by its length: the two may differ by at most toleranceSec under the
// alignment that fits best.
//
// The best fit is taken, not the first within tolerance: a jingle is about two
// seconds long, so a file without one is also within tolerance of the full
// recording, and every chapter would then start a jingle's length late.
func AlignListed(l Listed, durationSec, toleranceSec float64) (Aligned, error) {
	refuse := func(a Aligned, reason, format string, args ...any) (Aligned, error) {
		a.Chapters = nil
		return a, &AlignError{Reason: reason, Detail: fmt.Sprintf(format, args...)}
	}
	if err := checkTotal(durationSec); err != nil {
		return Aligned{}, err
	}
	if !finite(l.RuntimeSec, l.IntroSec, l.OutroSec) || l.RuntimeSec <= 0 || l.IntroSec < 0 || l.OutroSec < 0 {
		return refuse(Aligned{}, RefuseList, "the list has no usable length (%v s, intro %v s, outro %v s)", l.RuntimeSec, l.IntroSec, l.OutroSec)
	}
	best := Aligned{Alignment: AlignAsGiven, DiffSec: l.RuntimeSec - durationSec}
	shift := 0.0
	for _, c := range []struct {
		a          Alignment
		cut, shift float64
	}{
		{AlignNoIntro, l.IntroSec, l.IntroSec},
		{AlignNoOutro, l.OutroSec, 0},
		{AlignNoIntroOutro, l.IntroSec + l.OutroSec, l.IntroSec},
	} {
		if d := l.RuntimeSec - c.cut - durationSec; math.Abs(d) < math.Abs(best.DiffSec) {
			best, shift = Aligned{Alignment: c.a, DiffSec: d}, c.shift
		}
	}
	if math.Abs(best.DiffSec) > toleranceSec {
		return refuse(best, RefuseRuntime, "the list is for a recording of %.1f s and the file is %.1f s long", l.RuntimeSec, durationSec)
	}
	if len(l.Chapters) < 2 {
		return refuse(best, RefuseList, "the list has %d chapters", len(l.Chapters))
	}
	out := make([]Chapter, len(l.Chapters))
	for i, ch := range l.Chapters {
		start := ch.StartSec - shift
		if i == 0 {
			// The first chapter holds the jingle, so it starts the book either way.
			if !finite(ch.StartSec) || ch.StartSec < 0 {
				return refuse(best, RefuseList, "chapter 0 starts at %v s", ch.StartSec)
			}
			start = math.Max(0, start)
		}
		title := strings.TrimSpace(ch.Title)
		switch {
		case title == "":
			return refuse(best, RefuseList, "chapter %d has no title", i)
		case !finite(start) || start >= durationSec:
			return refuse(best, RefuseList, "chapter %d starts at %.1f s, outside the file", i, start)
		case i > 0 && start-out[i-1].StartSec < minListedChapterSec:
			return refuse(best, RefuseList, "chapter %d starts at %.1f s, less than %d s after the one before it", i, start, minListedChapterSec)
		}
		out[i] = Chapter{StartSec: start, Title: title}
	}
	best.Chapters = out
	return best, nil
}
