// file: internal/chapterverify/verdict.go
// version: 1.0.0
// guid: 6a3f8d29-b5e1-4c74-9a60-d2e7c1f48b05
// last-edited: 2026-12-03

package chapterverify

import (
	"errors"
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
	// MaxShiftSpreadSec is how far from the median offset a confirmed boundary
	// may sit and still count as agreeing with it ("the same amount").
	MaxShiftSpreadSec float64
	// MinShiftAgreement is the share of the confirmed offsets that must agree
	// with the median (lie within MaxShiftSpreadSec of it), in (0, 1]. A median
	// proves only that half the offsets are on one side of a number; a shift is
	// the claim that nearly all of them are at it.
	MinShiftAgreement float64
	// MinShiftSec is the dead band: a median offset smaller than this is a
	// narrator's natural pause before "Chapter seven", not a misaligned set, and
	// suggests no shift.
	MinShiftSec float64
	// NominalLagSec is subtracted from the median before it becomes the suggested
	// shift, for the pause a narrator leaves between the true boundary and the
	// announcement. Zero (the default) suggests exactly the median.
	NominalLagSec float64
	// MaxNoSpeechFraction is the share of the transitions that may come back
	// with no speech within tolerance before the set is not judged at all, in
	// (0, 1]. The share must EXCEED it: at the default of 0.5, exactly half silent
	// is still judged. A recogniser that heard nothing at most of the boundaries
	// (a silent stretch, a failed or empty recognition) says nothing about the
	// chapters, so Judge answers with an *IncompleteError, not a refusal.
	MaxNoSpeechFraction float64
	// MinUnannouncedFraction is the share of the transitions that must have
	// speech and no announcement for a refused set to be called unannounced (see
	// Verdict.MostlyUnannounced), in (0, 1]. The share must EXCEED it.
	MinUnannouncedFraction float64
}

// DefaultVerdictConfig is a 70 % pass line and, on a passing set, a shift
// suggested when at least three boundaries were confirmed, at least 80 % of
// them are within 1.5 s of their median, and that median is 2 s or more. More
// than half the boundaries silent is not judged, and more than half with speech
// but no announcement makes a refused set unannounced.
func DefaultVerdictConfig() VerdictConfig {
	return VerdictConfig{
		MinConfirmedFraction: 0.7,
		MinShiftSamples:      3,
		MaxShiftSpreadSec:    1.5,
		MinShiftAgreement:    0.8,
		MinShiftSec:          2,
		NominalLagSec:        0,

		MaxNoSpeechFraction:    0.5,
		MinUnannouncedFraction: 0.5,
	}
}

// Validate reports a config that cannot judge a set.
func (c VerdictConfig) Validate() error {
	switch {
	case !finite(c.MinConfirmedFraction) || c.MinConfirmedFraction <= 0 || c.MinConfirmedFraction > 1:
		return fmt.Errorf("chapterverify: MinConfirmedFraction must be in (0, 1], got %v", c.MinConfirmedFraction)
	case c.MinShiftSamples < 1:
		return fmt.Errorf("chapterverify: MinShiftSamples must be at least 1, got %d", c.MinShiftSamples)
	case !finite(c.MinShiftAgreement) || c.MinShiftAgreement <= 0 || c.MinShiftAgreement > 1:
		return fmt.Errorf("chapterverify: MinShiftAgreement must be in (0, 1], got %v", c.MinShiftAgreement)
	case !finite(c.MaxNoSpeechFraction) || c.MaxNoSpeechFraction <= 0 || c.MaxNoSpeechFraction > 1:
		return fmt.Errorf("chapterverify: MaxNoSpeechFraction must be in (0, 1], got %v", c.MaxNoSpeechFraction)
	case !finite(c.MinUnannouncedFraction) || c.MinUnannouncedFraction <= 0 || c.MinUnannouncedFraction > 1:
		return fmt.Errorf("chapterverify: MinUnannouncedFraction must be in (0, 1], got %v", c.MinUnannouncedFraction)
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
	// one stray announcement cannot move. It is reported, not decided on: a MAD
	// below a threshold proves only that half the offsets are close to the
	// median, so a shift needs the agreement share in ShiftSuggestion.
	MADSec float64
}

// ShiftSuggestion says the whole set is consistently off by one amount. Adding
// ShiftSec to every StartSec (ApplyShift) moves each boundary onto its
// announcement. A 20 s window can only see a shift that keeps the announcement
// inside it, so a larger shift shows as unconfirmed boundaries, not as this.
// It is only ever suggested for a passing set.
type ShiftSuggestion struct {
	ShiftSec float64
	// Samples is how many confirmed offsets were considered, and Agreeing how
	// many of them lie within MaxShiftSpreadSec of their median.
	Samples  int
	Agreeing int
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
// per-boundary list. Refusal is set exactly when Pass is false. Shift is only
// ever set on a passing set: the set is right but offset, and the job applies
// and records the shift. A failing set suggests nothing, because a set that
// does not announce its chapters is not known to be the same book.
type Verdict struct {
	Pass bool
	// Confirmed, Total and Fraction count the transitions in the set: every
	// boundary except those at 0 s.
	Confirmed int
	Total     int
	Fraction  float64
	Threshold float64
	// AtStart counts the boundaries at 0 s. The start of the book is not a
	// transition (nothing precedes it, and a book may open on credits or on the
	// first word), so they stay in Boundaries but are not in the denominator, the
	// offsets or the mismatch count.
	AtStart int
	// NoSpeech and NoAnnouncement count the transitions that came back with
	// those reasons (ReasonNoSpeech, ReasonNoAnnouncement).
	NoSpeech, NoAnnouncement int
	Offsets                  OffsetStats
	// NumberMismatches counts confirmed boundaries where the narrator announced a
	// different number than the provider's title carries. It does not affect Pass.
	NumberMismatches int
	Shift            *ShiftSuggestion
	Boundaries       []BoundaryResult
	Refusal          *Refusal
}

// ErrIncomplete is matched by errors.Is for an *IncompleteError.
var ErrIncomplete = errors.New("chapterverify: transcripts are missing for some boundaries")

// IncompleteError is Judge's answer when the set cannot be judged. Two
// shapes, never both: some boundary has no transcript at all (Missing: the job
// did not run, or failed, for it), or most boundaries have a transcript with no
// speech in it (Silent: a stretch of silence or a failed recognition). A
// refusal says "the narration does not announce these chapters", which is not
// known until every boundary has been listened to and heard. The caller re-runs
// the missing windows. Missing and Silent hold BoundaryResult.Index for each.
type IncompleteError struct {
	Missing []int
	Silent  []int
	Total   int
}

func (e *IncompleteError) Error() string {
	if len(e.Missing) == 0 {
		return fmt.Sprintf("chapterverify: %d of %d boundaries have no speech within reach of them (boundaries %v); the set has not been checked", len(e.Silent), e.Total, e.Silent)
	}
	return fmt.Sprintf("chapterverify: %d of %d boundaries have no transcript (boundaries %v); the set has not been checked", len(e.Missing), e.Total, e.Missing)
}

// Is makes errors.Is(err, ErrIncomplete) true.
func (e *IncompleteError) Is(target error) bool { return target == ErrIncomplete }

// Judge turns per-boundary results into a verdict. It returns an
// *IncompleteError, and no verdict, when any boundary (other than one at 0 s)
// has no transcript, or when more than MaxNoSpeechFraction of them have a
// transcript with no speech near the boundary: a refusal says "the narration
// does not announce these chapters", which is not known until every boundary
// has been listened to and the recogniser heard something.
func Judge(results []BoundaryResult, cfg VerdictConfig) (Verdict, error) {
	if err := cfg.Validate(); err != nil {
		return Verdict{}, err
	}
	var missing, silent []int
	transitions := 0
	for _, r := range results {
		if r.BoundarySec == 0 {
			continue
		}
		transitions++
		switch r.Reason {
		case ReasonNoTranscript:
			missing = append(missing, r.Index)
		case ReasonNoSpeech:
			silent = append(silent, r.Index)
		}
	}
	if len(missing) > 0 {
		return Verdict{}, &IncompleteError{Missing: missing, Total: transitions}
	}
	if exceedsShare(len(silent), transitions, cfg.MaxNoSpeechFraction) {
		return Verdict{}, &IncompleteError{Silent: silent, Total: transitions}
	}

	v := Verdict{Total: transitions, Threshold: cfg.MinConfirmedFraction, Boundaries: results}
	var offsets []float64
	for _, r := range results {
		if r.BoundarySec == 0 {
			v.AtStart++
			continue
		}
		switch r.Reason {
		case ReasonNoSpeech:
			v.NoSpeech++
		case ReasonNoAnnouncement:
			v.NoAnnouncement++
		}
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
	need := ceilShare(cfg.MinConfirmedFraction, v.Total)
	switch {
	case v.Total == 0 && v.AtStart > 0:
		v.Refusal = &Refusal{Reason: "every boundary is at the start of the book: there is no transition to check", Threshold: cfg.MinConfirmedFraction}
	case v.Total == 0:
		v.Refusal = &Refusal{Reason: "no boundaries to check", Threshold: cfg.MinConfirmedFraction}
	case v.Confirmed < need:
		v.Refusal = &Refusal{
			Reason: "too few boundaries announced", Confirmed: v.Confirmed, Total: v.Total,
			Fraction: v.Fraction, Threshold: cfg.MinConfirmedFraction,
		}
	default:
		v.Pass = true
	}
	if v.Refusal != nil {
		v.Refusal.Boundaries = results
	}

	if v.Pass {
		v.Shift = suggestShift(offsets, v.Offsets, cfg)
	}
	return v, nil
}

// MostlyUnannounced reports a refused set whose unconfirmed boundaries are
// mostly stretches of speech with no announcement in them (more than
// MinUnannouncedFraction of the transitions). That is a narrator who does not
// announce chapters, which a refusal of the set would misread as evidence
// about the set. A passing set is never unannounced. The caller still has to
// rule out announcements that sit away from the boundaries (see
// UnmatchedHeadings): those are evidence about the set.
func (v Verdict) MostlyUnannounced(cfg VerdictConfig) bool {
	return !v.Pass && exceedsShare(v.NoAnnouncement, v.Total, cfg.MinUnannouncedFraction)
}

// exceedsShare reports count > frac of n, without letting float error move it:
// 5 of 10 does not exceed 0.5.
func exceedsShare(count, n int, frac float64) bool {
	return n > 0 && float64(count) > frac*float64(n)+1e-9
}

// ceilShare is the smallest count that is at least frac of n, compared
// without letting float error move it: 7 of 10 must meet 0.7.
func ceilShare(frac float64, n int) int { return int(math.Ceil(frac*float64(n) - 1e-9)) }

// suggestShift says the set is off by the median when enough confirmed offsets
// sit on it. The test is the share of offsets within MaxShiftSpreadSec of the
// median, not the median absolute deviation: a MAD below a threshold only shows
// that half of them are close, so fifteen offsets at +3 s beside thirteen at
// +0.5 s would pass it and move every chapter by 3 s.
func suggestShift(offsets []float64, st OffsetStats, cfg VerdictConfig) *ShiftSuggestion {
	if st.N < cfg.MinShiftSamples || math.Abs(st.MedianSec) < cfg.MinShiftSec {
		return nil
	}
	agreeing := 0
	for _, o := range offsets {
		if math.Abs(o-st.MedianSec) <= cfg.MaxShiftSpreadSec+1e-9 {
			agreeing++
		}
	}
	if agreeing < ceilShare(cfg.MinShiftAgreement, st.N) {
		return nil
	}
	return &ShiftSuggestion{ShiftSec: st.MedianSec - cfg.NominalLagSec, Samples: st.N, Agreeing: agreeing, MADSec: st.MADSec}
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
