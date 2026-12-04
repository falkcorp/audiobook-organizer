// file: internal/chapterverify/verdict_test.go
// version: 1.0.0
// guid: a5c1e8f3-27d9-4b60-8e4a-9d3f0b6c2a71
// last-edited: 2026-12-03

package chapterverify

import (
	"fmt"
	"math"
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
// proposed boundary, for the first n chapters only.
func saysAtOffset(chapters []Chapter, lag float64, n int) []announce {
	var says []announce
	for i, c := range chapters {
		if i >= n {
			break
		}
		says = append(says, announce{at: c.StartSec + lag, text: numberedHeading(i) + " " + c.Title + "."})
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
		MinConfirmedFraction: 0.5, MinShiftSamples: 3, MaxShiftSpreadSec: 1.5, MinShiftSec: 2,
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
	v := verifyBook(t, chapters, saysAtOffset(chapters, 40, 10), DefaultVerdictConfig())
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

func TestJudgeMissingTranscriptsAreNamedNotCountedAsNarration(t *testing.T) {
	chapters := batmanChapters(4)
	results, err := MatchChapters(chapters, nil, DefaultMatchConfig())
	if err != nil {
		t.Fatal(err)
	}
	v, err := Judge(results, DefaultVerdictConfig())
	if err != nil {
		t.Fatal(err)
	}
	if v.Pass || !strings.Contains(v.Refusal.Error(), "no_transcript=4") {
		t.Fatalf("refusal = %v", v.Refusal)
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
		{MinConfirmedFraction: 0.7, MinShiftSamples: 1, MaxShiftSpreadSec: -1},
	} {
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
