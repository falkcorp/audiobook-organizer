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

// DetectedChapter is a chapter built from a gap and the announcement after it.
type DetectedChapter struct {
	Chapter
	// GapIndex is the position of the gap in the input slice.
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
	Gaps     []GapResult
}

// PlanGapWindows is PlanWindows for silence gaps: the windows the worker must
// transcribe, one around the end of each gap, merged where they overlap.
// Window.Boundaries index the gaps as passed in.
func PlanGapWindows(gaps []Gap, totalSec float64, cfg PlanConfig) ([]Window, error) {
	ends := make([]float64, len(gaps))
	for i, g := range gaps {
		ends[i] = g.EndSec
	}
	return planAround(ends, totalSec, cfg)
}

// DetectChapters builds a chapter list from silence gaps and the transcripts of
// the windows around them. A gap becomes a chapter only when the narration
// announces one (a marker; the provider-title rule has no title to use here)
// within tolerance of the end of the gap. The chapter starts where the gap
// ends, and its title comes from the announcement: "Chapter 7", "Prologue", or
// "Chapter 7: The Long Halloween" when a title was spoken.
//
// Gaps must lie inside the book and not overlap. They are processed in time
// order; GapIndex always refers to the position in the slice passed in, as it
// does for PlanGapWindows. Gaps in the result are in time order. Two gaps that claim the
// same spoken announcement keep the nearer one. The result lists a GapResult for
// every gap, so a caller can report what was rejected and why. It carries no
// policy about how many chapters make a usable set, and no leading chapter for
// opening credits before the first announcement.
func DetectChapters(gaps []Gap, transcripts []Transcript, totalSec float64, cfg DetectConfig) (Detection, error) {
	if err := cfg.Match.Validate(); err != nil {
		return Detection{}, err
	}
	if err := checkTotal(totalSec); err != nil {
		return Detection{}, err
	}
	if !finite(cfg.MinChapterSec) || cfg.MinChapterSec < 0 {
		return Detection{}, fmt.Errorf("chapterverify: MinChapterSec must be finite and non-negative, got %v", cfg.MinChapterSec)
	}
	type indexed struct {
		orig int
		gap  Gap
	}
	sorted := make([]indexed, len(gaps))
	for i, g := range gaps {
		if !finite(g.StartSec, g.EndSec) || g.StartSec < 0 || g.EndSec <= g.StartSec || g.EndSec > totalSec {
			return Detection{}, fmt.Errorf("chapterverify: gap %d [%v, %v] is not inside the book [0, %v]", i, g.StartSec, g.EndSec, totalSec)
		}
		sorted[i] = indexed{i, g}
	}
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].gap.StartSec < sorted[j].gap.StartSec })
	for i := 1; i < len(sorted); i++ {
		if sorted[i].gap.StartSec < sorted[i-1].gap.EndSec {
			return Detection{}, fmt.Errorf("chapterverify: gaps %d and %d overlap", sorted[i-1].orig, sorted[i].orig)
		}
	}

	segs, windows := collect(transcripts)
	det := Detection{Gaps: make([]GapResult, len(sorted))}
	for i, g := range sorted {
		r := matchBoundary(g.orig, Chapter{StartSec: g.gap.EndSec}, segs, windows, cfg.Match)
		det.Gaps[i] = GapResult{GapIndex: g.orig, Gap: g.gap, Accepted: r.Confirmed, Reason: r.Reason, Evidence: r.Evidence}
	}

	// An announcement is spoken once: when two gaps both reach it, only the gap
	// it is nearest to keeps it.
	claimed := map[int64]int{} // announcement time in ms -> gap index
	for i, gr := range det.Gaps {
		if !gr.Accepted {
			continue
		}
		key := int64(math.Round(gr.Evidence.AtSec * 1000))
		if j, taken := claimed[key]; taken {
			if math.Abs(gr.Evidence.OffsetSec) < math.Abs(det.Gaps[j].Evidence.OffsetSec) {
				det.Gaps[j].Accepted, det.Gaps[j].Reason = false, ReasonDuplicate
				claimed[key] = i
			} else {
				det.Gaps[i].Accepted, det.Gaps[i].Reason = false, ReasonDuplicate
			}
			continue
		}
		claimed[key] = i
	}

	prev := math.Inf(-1)
	for i := range det.Gaps {
		gr := &det.Gaps[i]
		if !gr.Accepted {
			continue
		}
		if gr.Gap.EndSec-prev < cfg.MinChapterSec {
			gr.Accepted, gr.Reason = false, ReasonTooClose
			continue
		}
		prev = gr.Gap.EndSec
		det.Chapters = append(det.Chapters, DetectedChapter{
			StartSec: gr.Gap.EndSec, Title: announcementTitle(*gr.Evidence),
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
