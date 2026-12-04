// file: internal/chapterverify/verdict.go
// version: 1.0.0
// guid: 6a3f8d29-b5e1-4c74-9a60-d2e7c1f48b05
// last-edited: 2026-12-03

package chapterverify

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// VerdictConfig sets when a chapter set passes and when it is called shifted.
type VerdictConfig struct {
	// MinConfirmedFraction is the share of boundaries that must be confirmed for
	// the set to pass, in (0, 1]. The plan's default is 0.7; phase 0 tunes it.
	MinConfirmedFraction float64
	// MinShiftSamples is how many confirmed boundaries a shift suggestion needs.
	MinShiftSamples int
	// MaxShiftSpreadSec is the largest median absolute deviation of the confirmed
	// offsets that still counts as "the same amount" for every chapter.
	MaxShiftSpreadSec float64
	// MinShiftSec is the dead band: a median offset smaller than this is a
	// narrator's natural pause before "Chapter seven", not a misaligned set, and
	// suggests no shift.
	MinShiftSec float64
	// NominalLagSec is subtracted from the median before it becomes the suggested
	// shift, for the pause a narrator leaves between the true boundary and the
	// announcement. Zero (the default) suggests exactly the median.
	NominalLagSec float64
}

// DefaultVerdictConfig is a 70 % pass line and a shift suggested when at least
// three boundaries agree within 1.5 s on an offset of 2 s or more.
func DefaultVerdictConfig() VerdictConfig {
	return VerdictConfig{
		MinConfirmedFraction: 0.7,
		MinShiftSamples:      3,
		MaxShiftSpreadSec:    1.5,
		MinShiftSec:          2,
		NominalLagSec:        0,
	}
}

// Validate reports a config that cannot judge a set.
func (c VerdictConfig) Validate() error {
	switch {
	case !finite(c.MinConfirmedFraction) || c.MinConfirmedFraction <= 0 || c.MinConfirmedFraction > 1:
		return fmt.Errorf("chapterverify: MinConfirmedFraction must be in (0, 1], got %v", c.MinConfirmedFraction)
	case c.MinShiftSamples < 1:
		return fmt.Errorf("chapterverify: MinShiftSamples must be at least 1, got %d", c.MinShiftSamples)
	case !finite(c.MaxShiftSpreadSec, c.MinShiftSec, c.NominalLagSec) || c.MaxShiftSpreadSec < 0 || c.MinShiftSec < 0:
		return fmt.Errorf("chapterverify: shift thresholds must be finite and non-negative")
	}
	return nil
}

// OffsetStats summarises the offsets of the confirmed boundaries.
type OffsetStats struct {
	N         int
	MedianSec float64
	// MADSec is the median absolute deviation from the median: the spread that
	// one stray announcement cannot move.
	MADSec float64
}

// ShiftSuggestion says the whole set is consistently off by one amount. Adding
// ShiftSec to every StartSec (ApplyShift) moves each boundary onto its
// announcement. A 20 s window can only see a shift that keeps the announcement
// inside it, so a larger shift shows as unconfirmed boundaries, not as this.
type ShiftSuggestion struct {
	ShiftSec float64
	Samples  int
	MADSec   float64
}

// Refusal is the record kept when a set does not pass: the numbers, per
// boundary, and what they add up to. It is never a best-effort apply.
type Refusal struct {
	Reason     string
	Confirmed  int
	Total      int
	Fraction   float64
	Threshold  float64
	Boundaries []BoundaryResult
}

// Error summarises the refusal; the per-boundary numbers are in Boundaries.
func (r *Refusal) Error() string {
	counts := map[Reason]int{}
	for _, b := range r.Boundaries {
		if !b.Confirmed {
			counts[b.Reason]++
		}
	}
	var parts []string
	for reason, n := range counts {
		parts = append(parts, fmt.Sprintf("%s=%d", reason, n))
	}
	sort.Strings(parts)
	return fmt.Sprintf("chapter set refused: %s: %d of %d boundaries confirmed (%.0f%%, need %.0f%%); unconfirmed: %s",
		r.Reason, r.Confirmed, r.Total, r.Fraction*100, r.Threshold*100, strings.Join(parts, " "))
}

// Verdict is the judgement of a chapter set. Boundaries is always the full
// per-boundary list. Refusal is set exactly when Pass is false. Shift may be
// set on a passing set: the set is right but offset, and the job applies and
// records the shift.
type Verdict struct {
	Pass      bool
	Confirmed int
	Total     int
	Fraction  float64
	Threshold float64
	Offsets   OffsetStats
	// NumberMismatches counts confirmed boundaries where the narrator announced a
	// different number than the provider's title carries. It does not affect Pass.
	NumberMismatches int
	Shift            *ShiftSuggestion
	Boundaries       []BoundaryResult
	Refusal          *Refusal
}

// Judge turns per-boundary results into a verdict.
func Judge(results []BoundaryResult, cfg VerdictConfig) (Verdict, error) {
	if err := cfg.Validate(); err != nil {
		return Verdict{}, err
	}
	v := Verdict{Total: len(results), Threshold: cfg.MinConfirmedFraction, Boundaries: results}
	var offsets []float64
	for _, r := range results {
		if r.Confirmed {
			v.Confirmed++
			if r.Evidence != nil {
				offsets = append(offsets, r.Evidence.OffsetSec)
				if r.Evidence.NumberMismatch {
					v.NumberMismatches++
				}
			}
		}
	}
	if v.Total > 0 {
		v.Fraction = float64(v.Confirmed) / float64(v.Total)
	}
	v.Offsets = offsetStats(offsets)

	// Integer comparison: 7 of 10 must pass a 0.7 line whatever the float error.
	need := int(math.Ceil(cfg.MinConfirmedFraction*float64(v.Total) - 1e-9))
	switch {
	case v.Total == 0:
		v.Refusal = &Refusal{Reason: "no boundaries to check", Threshold: cfg.MinConfirmedFraction}
	case v.Confirmed < need:
		v.Refusal = &Refusal{
			Reason: "too few boundaries announced", Confirmed: v.Confirmed, Total: v.Total,
			Fraction: v.Fraction, Threshold: cfg.MinConfirmedFraction, Boundaries: results,
		}
	default:
		v.Pass = true
	}
	if v.Refusal != nil && v.Refusal.Boundaries == nil {
		v.Refusal.Boundaries = results
	}

	st := v.Offsets
	shift := st.MedianSec - cfg.NominalLagSec
	if st.N >= cfg.MinShiftSamples && st.MADSec <= cfg.MaxShiftSpreadSec && math.Abs(st.MedianSec) >= cfg.MinShiftSec {
		v.Shift = &ShiftSuggestion{ShiftSec: shift, Samples: st.N, MADSec: st.MADSec}
	}
	return v, nil
}

func offsetStats(offsets []float64) OffsetStats {
	if len(offsets) == 0 {
		return OffsetStats{}
	}
	med := median(offsets)
	dev := make([]float64, len(offsets))
	for i, o := range offsets {
		dev[i] = math.Abs(o - med)
	}
	return OffsetStats{N: len(offsets), MedianSec: med, MADSec: median(dev)}
}

func median(vals []float64) float64 {
	s := append([]float64(nil), vals...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// ApplyShift returns the chapters moved by shiftSec. It is an error when a
// shifted start leaves [0, totalSec): a shift that pushes a chapter off the
// book means the set is not the same edition, and clamping would hide that.
func ApplyShift(chapters []Chapter, shiftSec, totalSec float64) ([]Chapter, error) {
	if err := checkTotal(totalSec); err != nil {
		return nil, err
	}
	if !finite(shiftSec) {
		return nil, fmt.Errorf("chapterverify: shift must be finite, got %v", shiftSec)
	}
	out := make([]Chapter, len(chapters))
	for i, c := range chapters {
		s := c.StartSec + shiftSec
		if !finite(s) || s < 0 || s >= totalSec {
			return nil, fmt.Errorf("chapterverify: shifting chapter %d from %v s by %v s leaves the book [0, %v)", i, c.StartSec, shiftSec, totalSec)
		}
		out[i] = Chapter{StartSec: s, Title: c.Title}
	}
	return out, nil
}
