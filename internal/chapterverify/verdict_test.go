// file: internal/chapterverify/verdict_test.go
// version: 1.0.0
// guid: a5c1e8f3-27d9-4b60-8e4a-9d3f0b6c2a71
// last-edited: 2026-12-03

package chapterverify

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
)

// verifyBook is the whole check on a synthetic book: plan the windows, let the
// fake worker transcribe what the narrator really says, match, judge.
func verifyBook(t *testing.T, proposed []Chapter, says []announce, vcfg VerdictConfig) Verdict {
	t.Helper()
	wins, err := PlanWindows(proposed, 5000, DefaultPlanConfig())
	if err != nil {
		t.Fatal(err)
	}
	results, err := MatchChapters(proposed, render(wins, says), DefaultMatchConfig())
	if err != nil {
		t.Fatal(err)
	}
	v, err := Judge(results, vcfg)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// saysAtOffset has the narrator announce every chapter `lag` seconds after its
// proposed boundary, for the first n chapters only. The others are narrated
// without a heading: there is speech at the boundary and nothing announced, which
// is not the same as a silent stretch.
func saysAtOffset(chapters []Chapter, lag float64, n int) []announce {
	var says []announce
	for i, c := range chapters {
		if i < n {
			says = append(says, announce{at: c.StartSec + lag, text: numberedHeading(i) + " " + c.Title + "."})
		}
		says = append(says, narration(c.StartSec+lag+3))
	}
	return says
}

func TestJudgeAlignedSetPasses(t *testing.T) {
	chapters := batmanChapters(10)
	v := verifyBook(t, chapters, saysAtOffset(chapters, 0.5, 10), DefaultVerdictConfig())
	if !v.Pass || v.Confirmed != 10 || v.Total != 10 || v.Refusal != nil {
		t.Fatalf("verdict = %+v", v)
	}
	if v.Shift != nil {
		t.Fatalf("an aligned set has a narrator's pause, not a shift: %+v", v.Shift)
	}
	if math.Abs(v.Offsets.MedianSec-0.5) > 0.1 {
		t.Fatalf("median offset = %v", v.Offsets.MedianSec)
	}
}

func TestJudgeThreshold(t *testing.T) {
	chapters := batmanChapters(10)
	tests := []struct {
		announced int
		wantPass  bool
	}{
		{10, true}, {8, true}, {7, true}, {6, false}, {1, false}, {0, false},
	}
	for _, tc := range tests {
		v := verifyBook(t, chapters, saysAtOffset(chapters, 0.5, tc.announced), DefaultVerdictConfig())
		if v.Pass != tc.wantPass || v.Confirmed != tc.announced {
			t.Errorf("%d announced: pass=%v confirmed=%d, want pass=%v", tc.announced, v.Pass, v.Confirmed, tc.wantPass)
		}
		if v.Pass != (v.Refusal == nil) {
			t.Errorf("%d announced: Pass=%v but Refusal=%v", tc.announced, v.Pass, v.Refusal)
		}
	}
}

func TestJudgeConfigurableThreshold(t *testing.T) {
	chapters := batmanChapters(10)
	says := saysAtOffset(chapters, 0.5, 5)
	cfg := DefaultVerdictConfig()
	cfg.MinConfirmedFraction = 0.5
	if v := verifyBook(t, chapters, says, cfg); !v.Pass {
		t.Fatalf("5 of 10 should pass a 0.5 line: %+v", v)
	}
	cfg.MinConfirmedFraction = 1
	if v := verifyBook(t, chapters, saysAtOffset(chapters, 0.5, 9), cfg); v.Pass {
		t.Fatal("9 of 10 should fail a 1.0 line")
	}
}

// A 20 s window can only see a shift that leaves the announcement inside it, so
// the shifted set here is off by 4 s. A set off by 40 s shows as unconfirmed
// boundaries (the next test), not as a shift.
func TestJudgeConsistentShift(t *testing.T) {
	chapters := batmanChapters(10)
	v := verifyBook(t, chapters, saysAtOffset(chapters, 4.2, 10), DefaultVerdictConfig())
	if !v.Pass {
		t.Fatalf("a set off by a few seconds still passes: %+v", v)
	}
	if v.Shift == nil {
		t.Fatalf("want a shift suggestion, offsets = %+v", v.Offsets)
	}
	if math.Abs(v.Shift.ShiftSec-4.2) > 0.1 || v.Shift.Samples != 10 || v.Shift.MADSec > 0.1 {
		t.Fatalf("shift = %+v", v.Shift)
	}

	shifted, err := ApplyShift(chapters, v.Shift.ShiftSec, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(shifted[3].StartSec-(chapters[3].StartSec+4.2)) > 0.1 || shifted[3].Title != chapters[3].Title {
		t.Fatalf("shifted chapter = %+v", shifted[3])
	}
}

func TestJudgeNegativeShift(t *testing.T) {
	chapters := batmanChapters(10)
	v := verifyBook(t, chapters, saysAtOffset(chapters, -3.5, 10), DefaultVerdictConfig())
	if !v.Pass || v.Shift == nil || math.Abs(v.Shift.ShiftSec+3.5) > 0.1 {
		t.Fatalf("verdict = %+v shift=%+v", v, v.Shift)
	}
}

func TestJudgeShiftNeedsLowSpreadAndSamples(t *testing.T) {
	chapters := batmanChapters(8)
	lags := []float64{2.5, 9, 3, 9.5, 2.2, 8.8, 3.3, 9.1}
	var says []announce
	for i, c := range chapters {
		says = append(says, announce{at: c.StartSec + lags[i], text: numberedHeading(i) + " " + c.Title + "."})
	}
	v := verifyBook(t, chapters, says, DefaultVerdictConfig())
	if !v.Pass || v.Shift != nil {
		t.Fatalf("scattered offsets pass but suggest no shift: pass=%v shift=%+v stats=%+v", v.Pass, v.Shift, v.Offsets)
	}

	// Two confirmed boundaries are too few to call a consistent shift.
	few := batmanChapters(3)
	v = verifyBook(t, few, saysAtOffset(few, 4, 2), VerdictConfig{
		MinConfirmedFraction: 0.5, MinShiftSamples: 3, MaxShiftSpreadSec: 1.5, MinShiftAgreement: 0.8, MinShiftSec: 2,
		MaxNoSpeechFraction: 0.5, MinUnannouncedFraction: 0.5,
	})
	if !v.Pass || v.Shift != nil {
		t.Fatalf("two samples: pass=%v shift=%+v", v.Pass, v.Shift)
	}
}

func TestJudgeNominalLag(t *testing.T) {
	chapters := batmanChapters(6)
	cfg := DefaultVerdictConfig()
	cfg.NominalLagSec = 0.5
	v := verifyBook(t, chapters, saysAtOffset(chapters, 4.5, 6), cfg)
	if v.Shift == nil || math.Abs(v.Shift.ShiftSec-4) > 0.1 {
		t.Fatalf("shift = %+v", v.Shift)
	}
}

// A set shifted by more than the window can see is refused, with the numbers.
func TestJudgeShiftBeyondTheWindowIsRefused(t *testing.T) {
	chapters := batmanChapters(10)
	says := saysAtOffset(chapters, 40, 10)
	for _, c := range chapters {
		says = append(says, narration(c.StartSec+1))
	}
	v := verifyBook(t, chapters, says, DefaultVerdictConfig())
	if v.Pass || v.Refusal == nil || v.Confirmed != 0 {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestJudgeUnannouncedSetIsRefusedWithNumbers(t *testing.T) {
	chapters := batmanChapters(10)
	var says []announce
	for _, c := range chapters {
		says = append(says, narration(c.StartSec+1), narration(c.StartSec+6))
	}
	v := verifyBook(t, chapters, says, DefaultVerdictConfig())
	if v.Pass || v.Refusal == nil {
		t.Fatalf("verdict = %+v", v)
	}
	r := v.Refusal
	if r.Confirmed != 0 || r.Total != 10 || r.Fraction != 0 || r.Threshold != 0.7 || len(r.Boundaries) != 10 {
		t.Fatalf("refusal = %+v", r)
	}
	for i, b := range r.Boundaries {
		if b.Index != i || b.BoundarySec != chapters[i].StartSec || b.Reason != ReasonNoAnnouncement || b.Confirmed {
			t.Errorf("boundary %d = %+v", i, b)
		}
	}
	msg := r.Error()
	for _, want := range []string{"0 of 10", "need 70%", "no_announcement=10"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal text %q lacks %q", msg, want)
		}
	}
}

// A boundary nobody listened to is not evidence about the set. Judge answers
// with a typed error naming the boundaries to re-run, never with a refusal.
func TestJudgeMissingTranscriptsAreIncompleteNotRefused(t *testing.T) {
	chapters := batmanChapters(4)

	t.Run("none transcribed", func(t *testing.T) {
		results, err := MatchChapters(chapters, nil, DefaultMatchConfig())
		if err != nil {
			t.Fatal(err)
		}
		_, err = Judge(results, DefaultVerdictConfig())
		var inc *IncompleteError
		if !errors.As(err, &inc) || !errors.Is(err, ErrIncomplete) {
			t.Fatalf("err = %v, want an *IncompleteError", err)
		}
		if !reflect.DeepEqual(inc.Missing, []int{0, 1, 2, 3}) || inc.Total != 4 {
			t.Fatalf("incomplete = %+v", inc)
		}
	})

	// The reviewer's case: 2 of 4 windows transcribed. It used to come back as
	// "refused ... no_transcript=2".
	t.Run("two of four windows", func(t *testing.T) {
		wins, err := PlanWindows(chapters, 5000, DefaultPlanConfig())
		if err != nil {
			t.Fatal(err)
		}
		trs := render(wins, saysAtOffset(chapters, 0.5, 4))
		results, err := MatchChapters(chapters, trs[:2], DefaultMatchConfig())
		if err != nil {
			t.Fatal(err)
		}
		v, err := Judge(results, DefaultVerdictConfig())
		var inc *IncompleteError
		if !errors.As(err, &inc) {
			t.Fatalf("err = %v, verdict %+v; want an *IncompleteError", err, v)
		}
		if !reflect.DeepEqual(inc.Missing, []int{2, 3}) {
			t.Fatalf("missing = %v, want [2 3]", inc.Missing)
		}
		if v.Refusal != nil || v.Pass {
			t.Fatalf("an incomplete set has no verdict: %+v", v)
		}
	})

	t.Run("a boundary at 0 s with no transcript does not make a set incomplete", func(t *testing.T) {
		results := []BoundaryResult{
			{Index: 0, BoundarySec: 0, Reason: ReasonNoTranscript},
			confirmedAt(1, 0.4), confirmedAt(2, 0.6),
		}
		if _, err := Judge(results, DefaultVerdictConfig()); err != nil {
			t.Fatal(err)
		}
	})
}

// boundariesWith returns n transitions of which the first `with` have the
// reason and the rest are confirmed.
func boundariesWith(n, with int, reason Reason) []BoundaryResult {
	out := make([]BoundaryResult, n)
	for i := range out {
		out[i] = BoundaryResult{Index: i, BoundarySec: float64(100 * (i + 1))}
		if i < with {
			out[i].Reason = reason
			continue
		}
		out[i].Confirmed, out[i].Reason = true, ReasonConfirmed
		out[i].Evidence = &Evidence{Kind: EvidenceMarker, OffsetSec: 0.5}
	}
	return out
}

// More than half the boundaries silent is not a refusal: the recogniser heard
// nothing, which says nothing about the chapters.
func TestJudgeMostlySilentIsIncompleteNotRefused(t *testing.T) {
	for _, tc := range []struct {
		silent         int
		wantIncomplete bool
	}{{10, true}, {6, true}, {5, false}, {0, false}} {
		v, err := Judge(boundariesWith(10, tc.silent, ReasonNoSpeech), DefaultVerdictConfig())
		var inc *IncompleteError
		if got := errors.As(err, &inc); got != tc.wantIncomplete {
			t.Fatalf("%d of 10 silent: err = %v, want incomplete=%v", tc.silent, err, tc.wantIncomplete)
		}
		if tc.wantIncomplete {
			if !errors.Is(err, ErrIncomplete) || len(inc.Silent) != tc.silent || len(inc.Missing) != 0 || inc.Total != 10 || v.Refusal != nil {
				t.Fatalf("%d of 10 silent: incomplete = %+v verdict = %+v", tc.silent, inc, v)
			}
			if !strings.Contains(err.Error(), "no speech") {
				t.Fatalf("error text %q does not say why", err)
			}
		} else if v.NoSpeech != tc.silent {
			t.Fatalf("%d of 10 silent: verdict counts %d", tc.silent, v.NoSpeech)
		}
	}
}

func TestVerdictMostlyUnannounced(t *testing.T) {
	cfg := DefaultVerdictConfig()
	for _, tc := range []struct {
		unannounced int
		want        bool
	}{{10, true}, {6, true}, {5, false}, {0, false}} {
		v, err := Judge(boundariesWith(10, tc.unannounced, ReasonNoAnnouncement), cfg)
		if err != nil {
			t.Fatal(err)
		}
		// 10 - n confirmed: the set is refused unless at least 7 are confirmed.
		if got := v.MostlyUnannounced(cfg); got != (tc.want && !v.Pass) {
			t.Fatalf("%d of 10 without an announcement (pass=%v): MostlyUnannounced = %v, want %v", tc.unannounced, v.Pass, got, tc.want)
		}
		if v.NoAnnouncement != tc.unannounced {
			t.Fatalf("verdict counts %d, want %d", v.NoAnnouncement, tc.unannounced)
		}
	}
	// A passing set is never unannounced, however the rest came out.
	v, _ := Judge(boundariesWith(10, 0, ReasonNoAnnouncement), cfg)
	if !v.Pass || v.MostlyUnannounced(cfg) {
		t.Fatalf("a passing set must not be unannounced: %+v", v)
	}
}

func TestJudgeEdgeCases(t *testing.T) {
	v, err := Judge(nil, DefaultVerdictConfig())
	if err != nil {
		t.Fatal(err)
	}
	if v.Pass || v.Refusal == nil || v.Total != 0 {
		t.Fatalf("an empty set cannot pass: %+v", v)
	}
	for _, bad := range []VerdictConfig{
		{},
		{MinConfirmedFraction: 0, MinShiftSamples: 1},
		{MinConfirmedFraction: 1.5, MinShiftSamples: 1},
		{MinConfirmedFraction: math.NaN(), MinShiftSamples: 1},
		{MinConfirmedFraction: 0.7, MinShiftSamples: 0},
		{MinConfirmedFraction: 0.7, MinShiftSamples: 1, MaxShiftSpreadSec: -1, MinShiftAgreement: 0.8},
		{MinConfirmedFraction: 0.7, MinShiftSamples: 1},
		{MinConfirmedFraction: 0.7, MinShiftSamples: 1, MinShiftAgreement: 1.1},
		{MinConfirmedFraction: 0.7, MinShiftSamples: 1, MinShiftAgreement: math.NaN()},
	} {
		if _, err := Judge(nil, bad); err == nil {
			t.Errorf("config %+v should be refused", bad)
		}
	}
	// The two share limits are validated as well: a limit of zero would call every
	// set silent or unannounced.
	for _, mutate := range []func(*VerdictConfig){
		func(c *VerdictConfig) { c.MaxNoSpeechFraction = 0 },
		func(c *VerdictConfig) { c.MaxNoSpeechFraction = 1.1 },
		func(c *VerdictConfig) { c.MinUnannouncedFraction = 0 },
		func(c *VerdictConfig) { c.MinUnannouncedFraction = math.NaN() },
	} {
		bad := DefaultVerdictConfig()
		mutate(&bad)
		if _, err := Judge(nil, bad); err == nil {
			t.Errorf("config %+v should be refused", bad)
		}
	}
}

func TestJudgeFloatThresholdIsExact(t *testing.T) {
	// 7 of 10 against 0.7, and 0.1 steps that accumulate float error.
	for total := 1; total <= 30; total++ {
		for _, frac := range []float64{0.1, 0.3, 0.7, 0.9} {
			need := int(math.Ceil(frac*float64(total) - 1e-9))
			for confirmed := 0; confirmed <= total; confirmed++ {
				results := make([]BoundaryResult, total)
				for i := range results {
					// A boundary at 0 s is not a transition, so give each its own time.
					results[i].BoundarySec = float64(100 * (i + 1))
					results[i].Confirmed = i < confirmed
				}
				cfg := DefaultVerdictConfig()
				cfg.MinConfirmedFraction = frac
				v, _ := Judge(results, cfg)
				// Independent check with exact rationals: confirmed/total >= p/100.
				p := int(math.Round(frac * 100))
				want := confirmed*100 >= p*total
				if v.Pass != want {
					t.Fatalf("%d of %d at %v: pass=%v want %v (need %d)", confirmed, total, frac, v.Pass, want, need)
				}
			}
		}
	}
}

func TestApplyShiftBounds(t *testing.T) {
	chapters := []Chapter{{StartSec: 2, Title: "Year One"}, {StartSec: 90, Title: "Hush"}}
	if _, err := ApplyShift(chapters, -3, 100); err == nil {
		t.Error("shifting a chapter below zero must be refused")
	}
	if _, err := ApplyShift(chapters, 10, 100); err == nil {
		t.Error("shifting a chapter past the end must be refused")
	}
	if _, err := ApplyShift(chapters, math.NaN(), 100); err == nil {
		t.Error("a NaN shift must be refused")
	}
	got, err := ApplyShift(chapters, 5, 100)
	if err != nil || got[0].StartSec != 7 || got[1].StartSec != 95 || chapters[0].StartSec != 2 {
		t.Fatalf("got %+v err %v (input must not change)", got, err)
	}
}

// Provider sets number chapters their own way: every boundary can sit on a
// real announcement while every number is one off. That passes, with the
// disagreement counted.
func TestJudgeNumberMismatchesAreCountedNotRefused(t *testing.T) {
	chapters := batmanChapters(6)
	for i := range chapters {
		chapters[i].Title = fmt.Sprintf("Chapter %d", i+2) // the provider counted a title card as chapter 1
	}
	var says []announce
	for i, c := range chapters {
		says = append(says, announce{at: c.StartSec + 0.5, text: numberedHeading(i) + " The Cult."})
	}
	v := verifyBook(t, chapters, says, DefaultVerdictConfig())
	if !v.Pass || v.Confirmed != 6 || v.NumberMismatches != 6 || v.Refusal != nil {
		t.Fatalf("verdict = pass %v confirmed %d mismatches %d refusal %v", v.Pass, v.Confirmed, v.NumberMismatches, v.Refusal)
	}
	if ev := v.Boundaries[0].Evidence; ev.ExpectedNumber != 2 || ev.Number != 1 || !ev.NumberMismatch {
		t.Fatalf("evidence = %+v", ev)
	}
}

// confirmedAt is a confirmed boundary with the given offset, on the batmanChapters grid.
func confirmedAt(i int, offset float64) BoundaryResult {
	b := 100 + 300*float64(i)
	return BoundaryResult{
		Index: i, BoundarySec: b, Confirmed: true, Reason: ReasonConfirmed,
		Evidence: &Evidence{Kind: EvidenceMarker, AtSec: b + offset, OffsetSec: offset},
	}
}

func unconfirmedAt(i int, reason Reason) BoundaryResult {
	return BoundaryResult{Index: i, BoundarySec: 100 + 300*float64(i), Reason: reason}
}

// A shift moves every chapter, so it needs nearly every offset on the median,
// not just half of them. These are the reviewer's inputs.
func TestJudgeShiftNeedsAgreementNotJustAMedian(t *testing.T) {
	build := func(offsets []float64, unconfirmed int) []BoundaryResult {
		var rs []BoundaryResult
		for i, o := range offsets {
			rs = append(rs, confirmedAt(i, o))
		}
		for j := 0; j < unconfirmed; j++ {
			rs = append(rs, unconfirmedAt(len(offsets)+j, ReasonNoAnnouncement))
		}
		return rs
	}
	repeat := func(v float64, n int) []float64 {
		out := make([]float64, n)
		for i := range out {
			out[i] = v
		}
		return out
	}

	tests := []struct {
		name        string
		offsets     []float64
		unconfirmed int
		wantPass    bool
		wantShift   bool
	}{
		{name: "15 at +3.0 beside 13 at +0.5: median is 3.0 but barely half agree",
			offsets: append(repeat(3.0, 15), repeat(0.5, 13)...), wantPass: true},
		{name: "[2.0, 2.2, 9.5]: the median is 2.2 and one in three is a stray",
			offsets: []float64{2.0, 2.2, 9.5}, wantPass: true},
		{name: "a failing set (3 of 20 at +4.1, +4.3, +4.6) suggests nothing",
			offsets: []float64{4.1, 4.3, 4.6}, unconfirmed: 17, wantPass: false},
		{name: "14 at +3.0 and one stray still agree (14 of 15)",
			offsets: append(repeat(3.0, 14), 9.0), wantPass: true, wantShift: true},
		{name: "exactly 80% agreeing is enough",
			offsets: append(repeat(3.0, 8), 9.0, 9.5), wantPass: true, wantShift: true},
		{name: "79% is not",
			offsets: append(repeat(3.0, 11), 9.0, 9.5, 8.7), wantPass: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := Judge(build(tc.offsets, tc.unconfirmed), DefaultVerdictConfig())
			if err != nil {
				t.Fatal(err)
			}
			if v.Pass != tc.wantPass {
				t.Fatalf("Pass = %v, want %v (confirmed %d of %d)", v.Pass, tc.wantPass, v.Confirmed, v.Total)
			}
			if (v.Shift != nil) != tc.wantShift {
				t.Fatalf("Shift = %+v, want one: %v (offsets %+v)", v.Shift, tc.wantShift, v.Offsets)
			}
			if v.Shift != nil && (v.Shift.Agreeing == 0 || v.Shift.Agreeing > v.Shift.Samples) {
				t.Fatalf("shift = %+v", v.Shift)
			}
		})
	}
}

func TestJudgeShiftAgreementIsConfigurable(t *testing.T) {
	offsets := []float64{3, 3, 3, 3, 9}
	var rs []BoundaryResult
	for i, o := range offsets {
		rs = append(rs, confirmedAt(i, o))
	}
	cfg := DefaultVerdictConfig()
	cfg.MinShiftAgreement = 0.8
	if v, _ := Judge(rs, cfg); v.Shift == nil {
		t.Fatal("4 of 5 agree: want a shift at 0.8")
	}
	cfg.MinShiftAgreement = 0.9
	if v, _ := Judge(rs, cfg); v.Shift != nil {
		t.Fatalf("4 of 5 agree: no shift at 0.9, got %+v", v.Shift)
	}
}

// The first boundary of a book is where the book starts, not a transition.
func TestJudgeBoundaryAtZeroIsReportedNotCounted(t *testing.T) {
	t.Run("excluded from the denominator", func(t *testing.T) {
		// Chapter one at 0 s plus three transitions of which two are announced.
		results := []BoundaryResult{
			{Index: 0, BoundarySec: 0, Reason: ReasonNoAnnouncement},
			confirmedAt(1, 0.5), confirmedAt(2, 0.4), unconfirmedAt(3, ReasonNoAnnouncement),
		}
		cfg := DefaultVerdictConfig()
		cfg.MinConfirmedFraction = 0.6
		v, err := Judge(results, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if v.Total != 3 || v.Confirmed != 2 || v.AtStart != 1 || !v.Pass {
			t.Fatalf("total %d confirmed %d atStart %d pass %v; want 3, 2, 1, true", v.Total, v.Confirmed, v.AtStart, v.Pass)
		}
		if len(v.Boundaries) != 4 {
			t.Fatalf("Boundaries must still list every boundary, got %d", len(v.Boundaries))
		}
	})
	t.Run("a confirmed boundary at 0 s adds nothing", func(t *testing.T) {
		results := []BoundaryResult{confirmedAt(0, 0.2), unconfirmedAt(1, ReasonNoAnnouncement), unconfirmedAt(2, ReasonNoAnnouncement)}
		results[0].BoundarySec = 0
		v, _ := Judge(results, DefaultVerdictConfig())
		if v.Pass || v.Confirmed != 0 || v.Total != 2 || v.Offsets.N != 0 {
			t.Fatalf("verdict = %+v", v)
		}
	})
	t.Run("nothing but the start", func(t *testing.T) {
		v, err := Judge([]BoundaryResult{{Index: 0, BoundarySec: 0, Reason: ReasonNoAnnouncement}}, DefaultVerdictConfig())
		if err != nil {
			t.Fatal(err)
		}
		if v.Pass || v.Refusal == nil || v.Total != 0 || v.AtStart != 1 || !strings.Contains(v.Refusal.Reason, "start of the book") {
			t.Fatalf("verdict = %+v", v)
		}
	})
}
