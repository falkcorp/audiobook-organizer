// file: internal/chapterverify/plan.go
// version: 1.0.0
// guid: 9e1c5a37-4b82-4d60-a7f3-0c2d8b6e4a15
// last-edited: 2026-12-03

package chapterverify

import (
	"fmt"
	"math"
	"sort"
)

// PlanConfig sets the shape of the transcript windows. The defaults are the
// plan's starting values and are tunable from the phase-0 sample.
type PlanConfig struct {
	// LeadSec is how far before each boundary its window starts. Zero is valid
	// (start exactly at the boundary).
	LeadSec float64
	// LengthSec is the window length before clamping to the book.
	LengthSec float64
}

// DefaultPlanConfig is a 20 s window starting 5 s before the boundary.
func DefaultPlanConfig() PlanConfig { return PlanConfig{LeadSec: 5, LengthSec: 20} }

// Validate reports a config that cannot produce a window.
func (c PlanConfig) Validate() error {
	if !finite(c.LeadSec, c.LengthSec) || c.LeadSec < 0 || c.LengthSec <= 0 {
		return fmt.Errorf("chapterverify: plan config needs LeadSec >= 0 and LengthSec > 0 (got lead %v, length %v)", c.LeadSec, c.LengthSec)
	}
	return nil
}

// PlanWindows returns the windows to transcribe for the proposed chapters: one
// per boundary, clamped to [0, totalSec], with windows that overlap or touch
// merged into one so no audio is decoded twice. The result is ordered by start,
// and each Window.Boundaries holds the chapter indexes (positions in chapters)
// it covers, ascending.
//
// A chapter whose StartSec is negative, not finite, or not before totalSec is
// an error: it is a bad chapter set, and silently dropping its window would
// let the set pass with an unchecked boundary.
//
// A book with very short chapters merges into long windows; the cost is still
// bounded by the book's own duration.
func PlanWindows(chapters []Chapter, totalSec float64, cfg PlanConfig) ([]Window, error) {
	starts := make([]float64, len(chapters))
	for i, c := range chapters {
		starts[i] = c.StartSec
	}
	return planAround(starts, nil, totalSec, cfg)
}

// planAround is PlanWindows for bare boundary times; PlanGapWindows plans its
// windows with it. ids names each boundary in Window.Boundaries; nil means its
// position in boundaries.
func planAround(boundaries []float64, ids []int, totalSec float64, cfg PlanConfig) ([]Window, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := checkTotal(totalSec); err != nil {
		return nil, err
	}
	wins := make([]Window, 0, len(boundaries))
	for i, b := range boundaries {
		id := i
		if ids != nil {
			id = ids[i]
		}
		if !finite(b) || b < 0 || b >= totalSec {
			return nil, fmt.Errorf("chapterverify: boundary %d at %v s is outside the book [0, %v)", id, b, totalSec)
		}
		start := math.Max(0, b-cfg.LeadSec)
		end := math.Min(totalSec, b-cfg.LeadSec+cfg.LengthSec)
		wins = append(wins, Window{StartSec: start, EndSec: end, Boundaries: []int{id}})
	}
	sort.SliceStable(wins, func(i, j int) bool {
		if wins[i].StartSec != wins[j].StartSec {
			return wins[i].StartSec < wins[j].StartSec
		}
		return wins[i].EndSec < wins[j].EndSec
	})
	var merged []Window
	for _, w := range wins {
		if n := len(merged); n > 0 && w.StartSec <= merged[n-1].EndSec {
			last := &merged[n-1]
			last.EndSec = math.Max(last.EndSec, w.EndSec)
			last.Boundaries = append(last.Boundaries, w.Boundaries...)
			continue
		}
		merged = append(merged, w)
	}
	for i := range merged {
		sort.Ints(merged[i].Boundaries)
	}
	return merged, nil
}
