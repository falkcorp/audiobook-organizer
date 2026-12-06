// file: internal/chapterverify/detect.go
// version: 1.0.0
// guid: c8e2b6d4-1f90-4a53-b7c8-3e5d9a0f6b21
// last-edited: 2026-12-03

package chapterverify

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Gap is a stretch of silence found by the audio pass. The next chapter, if
// there is one, starts when the silence ends.
type Gap struct{ StartSec, EndSec float64 }

// DetectConfig tunes the `detected` source.
type DetectConfig struct {
	// Match bounds where an announcement may sit relative to the gap's end. Its
	// defaults are tighter than a provider boundary's: the narrator speaks right
	// after the silence, and an announcement more than a second BEFORE the end of
	// the gap belongs to the gap before it.
	Match MatchConfig
	// MinChapterSec drops a candidate that would start closer than this to the
	// previous accepted chapter.
	MinChapterSec float64
}

// DefaultDetectConfig accepts an announcement from 1 s before to 6 s after the
// end of a gap, and chapters at least 1 s long (the plan's section 3.3 floor).
func DefaultDetectConfig() DetectConfig {
	return DetectConfig{Match: MatchConfig{EarlySec: 1, LateSec: 6}, MinChapterSec: 1}
}

// StartOfBook is the GapIndex of the implicit boundary at 0 s, and the entry
// in Window.Boundaries that stands for it.
const StartOfBook = -1

// DetectedChapter is a chapter built from a gap and the announcement after it.
type DetectedChapter struct {
	Chapter
	// GapIndex is the position of the gap in the input slice, or StartOfBook for
	// a chapter that begins at the start of the book with no gap before it.
	GapIndex int
	Evidence Evidence
}

// GapResult is the outcome for one gap, accepted or not.
type GapResult struct {
	GapIndex int
	Gap      Gap
	Accepted bool
	Reason   Reason
	Evidence *Evidence
}

// Detection is the result of DetectChapters.
type Detection struct {
	Chapters []DetectedChapter
	// Gaps has one entry per input gap, in time order, each carrying its input
	// position in GapIndex.
	Gaps []GapResult
	// Start is the outcome for the implicit boundary at 0 s: the book opening
	// with its first announcement and no silence before it. It is nil when a gap
	// begins at 0 s, which is the start of the book already.
	Start *GapResult
}

// plannedGap is one input gap with its place in time order and, unless it is
// trailing, where its announcement is looked for and where its chapter starts.
type plannedGap struct {
	orig     int
	gap      Gap
	trailing bool
	at       float64
	start    float64
}

// validateGaps checks every gap against the book and against each other and
// returns them in time order. It is the one place a gap is judged valid, used
// by PlanGapWindows and DetectChapters alike.
func validateGaps(gaps []Gap, totalSec float64) ([]plannedGap, error) {
	if err := checkTotal(totalSec); err != nil {
		return nil, err
	}
	sorted := make([]plannedGap, len(gaps))
	for i, g := range gaps {
		if !finite(g.StartSec, g.EndSec) || g.StartSec < 0 || g.EndSec <= g.StartSec || g.EndSec > totalSec {
			return nil, fmt.Errorf("chapterverify: gap %d [%v, %v] is not inside the book [0, %v]", i, g.StartSec, g.EndSec, totalSec)
		}
		sorted[i] = plannedGap{orig: i, gap: g}
	}
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].gap.StartSec < sorted[j].gap.StartSec })
	for i := 1; i < len(sorted); i++ {
		if sorted[i].gap.StartSec < sorted[i-1].gap.EndSec {
			return nil, fmt.Errorf("chapterverify: gaps %d and %d overlap", sorted[i-1].orig, sorted[i].orig)
		}
	}
	return sorted, nil
}

// planGaps is validateGaps plus the decisions both the planner and the
// detector must agree on:
//
//   - A gap that runs to the end of the book is trailing silence: no chapter
//     follows it, and there is nothing after it to transcribe. It is dropped.
//   - A chapter starts where the silence before it ends, and its announcement is
//     looked for there. For a gap that begins at 0 s the chapter starts at 0 s
//     (the book's leading silence is not a stretch no chapter covers) and the
//     announcement is still looked for at the end of the gap.
//   - The start of the book is an implicit boundary unless a gap already begins
//     there: a book that opens "Chapter One." has no silence before it to find.
func planGaps(gaps []Gap, totalSec float64) (sorted []plannedGap, implicitStart bool, err error) {
	sorted, err = validateGaps(gaps, totalSec)
	if err != nil {
		return nil, false, err
	}
	implicitStart = true
	for i := range sorted {
		g := &sorted[i]
		g.trailing = g.gap.EndSec >= totalSec
		g.at, g.start = g.gap.EndSec, g.gap.EndSec
		if g.gap.StartSec == 0 {
			g.start = 0
			if !g.trailing {
				implicitStart = false
			}
		}
	}
	return sorted, implicitStart, nil
}

// PlanGapWindows is PlanWindows for silence gaps: the windows the worker must
// transcribe, one around the end of each gap that a chapter can follow, merged
// where they overlap. A gap that runs to the end of the book gets none. When no
// gap begins at 0 s there is also a window at the start of the book, for the
// implicit first boundary.
//
// Window.Boundaries index the gaps as passed in, and hold StartOfBook for that
// first window's boundary.
func PlanGapWindows(gaps []Gap, totalSec float64, cfg PlanConfig) ([]Window, error) {
	sorted, implicit, err := planGaps(gaps, totalSec)
	if err != nil {
		return nil, err
	}
	var at []float64
	var ids []int
	if implicit {
		at, ids = append(at, 0), append(ids, StartOfBook)
	}
	for _, g := range sorted {
		if !g.trailing {
			at, ids = append(at, g.at), append(ids, g.orig)
		}
	}
	return planAround(at, ids, totalSec, cfg)
}

// DetectChapters builds a chapter list from silence gaps and the transcripts of
// the windows around them. A gap becomes a chapter only when the narration
// announces one (a marker; the provider-title rule has no title to use here)
// within tolerance of the end of the gap. The chapter starts where the gap
// ends, and its title comes from the announcement: "Chapter 7", "Prologue", or
// "Chapter 7: The Long Halloween" when a title was spoken.
//
// The start of the book is a boundary too. A book that opens with its first
// announcement and no silence before it gets that chapter at 0 s (GapIndex
// StartOfBook, outcome in Detection.Start); a gap that begins at 0 s yields a
// chapter that starts at 0 s, so no leading stretch is left outside every
// chapter. A gap that runs to the end of the book is trailing silence and is
// rejected as ReasonTrailingGap, consistently with PlanGapWindows, which plans
// no window for it.
//
// Gaps must lie inside the book and not overlap. They are processed in time
// order; GapIndex always refers to the position in the slice passed in, as it
// does for PlanGapWindows. Gaps in the result are in time order. An
// announcement is given to the boundary nearest to it, exactly as in
// MatchChapters: two gaps that reach the same spoken announcement keep the
// nearer one and the other is ReasonDuplicate. The result lists a GapResult for
// every gap, so a caller can report what was rejected and why. It carries no
// policy about how many chapters make a usable set, and no leading chapter for
// opening credits before the first announcement.
func DetectChapters(gaps []Gap, transcripts []Transcript, totalSec float64, cfg DetectConfig) (Detection, error) {
	if err := cfg.Match.Validate(); err != nil {
		return Detection{}, err
	}
	if !finite(cfg.MinChapterSec) || cfg.MinChapterSec < 0 {
		return Detection{}, fmt.Errorf("chapterverify: MinChapterSec must be finite and non-negative, got %v", cfg.MinChapterSec)
	}
	sorted, implicit, err := planGaps(gaps, totalSec)
	if err != nil {
		return Detection{}, err
	}
	p, err := newPool(transcripts)
	if err != nil {
		return Detection{}, err
	}

	// One probe per boundary a chapter can follow, in time order; the implicit
	// start first. starts[k] is where probes[k]'s chapter would begin.
	var probes []probe
	var starts []float64
	if implicit {
		probes = append(probes, p.probe(StartOfBook, 0, "", cfg.Match))
		starts = append(starts, 0)
	}
	for _, g := range sorted {
		if !g.trailing {
			probes = append(probes, p.probe(g.orig, g.at, "", cfg.Match))
			starts = append(starts, g.start)
		}
	}
	results := resolve(probes)

	det := Detection{Gaps: make([]GapResult, len(sorted))}
	var entries []*GapResult // time order, parallel to starts
	k := 0
	take := func(gap Gap) *GapResult {
		r := results[k]
		k++
		return &GapResult{GapIndex: r.Index, Gap: gap, Accepted: r.Confirmed, Reason: r.Reason, Evidence: r.Evidence}
	}
	if implicit {
		st := take(Gap{})
		det.Start = st
		entries = append(entries, st)
	}
	for i, g := range sorted {
		if g.trailing {
			det.Gaps[i] = GapResult{GapIndex: g.orig, Gap: g.gap, Reason: ReasonTrailingGap}
			continue
		}
		det.Gaps[i] = *take(g.gap)
		entries = append(entries, &det.Gaps[i])
	}

	prev := math.Inf(-1)
	for j, gr := range entries {
		if !gr.Accepted {
			continue
		}
		if starts[j]-prev < cfg.MinChapterSec {
			gr.Accepted, gr.Reason = false, ReasonTooClose
			continue
		}
		prev = starts[j]
		det.Chapters = append(det.Chapters, DetectedChapter{
			Chapter:  Chapter{StartSec: starts[j], Title: announcementTitle(*gr.Evidence)},
			GapIndex: gr.GapIndex,
			Evidence: *gr.Evidence,
		})
	}
	return det, nil
}

// announcementTitle is the chapter title for a spoken heading: the keyword,
// then the number as digits, then the spoken title when there was one.
func announcementTitle(ev Evidence) string {
	label := capitalise(ev.Keyword)
	if ev.HasNumber {
		label += " " + strconv.Itoa(ev.Number)
	}
	if ev.SpokenTitle != "" {
		label += ": " + ev.SpokenTitle
	}
	return label
}

func capitalise(s string) string {
	if s == "" {
		return s
	}
	r := []rune(strings.ToLower(s))
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}
