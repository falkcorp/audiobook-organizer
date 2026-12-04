// file: internal/chapterverify/plan_test.go
// version: 1.0.0
// guid: 8b4e0c61-d3a7-4f92-b5e8-2a9f6d1c7e30
// last-edited: 2026-12-03

package chapterverify

import (
	"math"
	"reflect"
	"testing"
)

func TestPlanWindows(t *testing.T) {
	cfg := DefaultPlanConfig()
	tests := []struct {
		name     string
		starts   []float64
		total    float64
		cfg      PlanConfig
		want     []Window
		wantFail bool
	}{
		{name: "one boundary mid-book", starts: []float64{100}, total: 1000, cfg: cfg,
			want: []Window{{95, 115, []int{0}}}},
		{name: "clamped at book start", starts: []float64{2}, total: 1000, cfg: cfg,
			want: []Window{{0, 17, []int{0}}}},
		{name: "chapter at zero", starts: []float64{0}, total: 1000, cfg: cfg,
			want: []Window{{0, 15, []int{0}}}},
		{name: "clamped at book end", starts: []float64{95}, total: 100, cfg: cfg,
			want: []Window{{90, 100, []int{0}}}},
		{name: "overlapping windows merge", starts: []float64{100, 110}, total: 1000, cfg: cfg,
			want: []Window{{95, 125, []int{0, 1}}}},
		{name: "touching windows merge", starts: []float64{100, 120}, total: 1000, cfg: cfg,
			want: []Window{{95, 135, []int{0, 1}}}},
		{name: "one second apart stay apart", starts: []float64{100, 121}, total: 1000, cfg: cfg,
			want: []Window{{95, 115, []int{0}}, {116, 136, []int{1}}}},
		{name: "chain of three merges into one", starts: []float64{100, 112, 124}, total: 1000, cfg: cfg,
			want: []Window{{95, 139, []int{0, 1, 2}}}},
		{name: "unsorted chapters keep their own indexes", starts: []float64{500, 100, 110}, total: 1000, cfg: cfg,
			want: []Window{{95, 125, []int{1, 2}}, {495, 515, []int{0}}}},
		{name: "custom lead and length", starts: []float64{100}, total: 1000, cfg: PlanConfig{LeadSec: 10, LengthSec: 60},
			want: []Window{{90, 150, []int{0}}}},
		{name: "zero lead", starts: []float64{100}, total: 1000, cfg: PlanConfig{LeadSec: 0, LengthSec: 20},
			want: []Window{{100, 120, []int{0}}}},
		{name: "no chapters", starts: nil, total: 1000, cfg: cfg, want: nil},
		{name: "start at total", starts: []float64{1000}, total: 1000, cfg: cfg, wantFail: true},
		{name: "start past total", starts: []float64{1200}, total: 1000, cfg: cfg, wantFail: true},
		{name: "negative start", starts: []float64{-1}, total: 1000, cfg: cfg, wantFail: true},
		{name: "NaN start", starts: []float64{math.NaN()}, total: 1000, cfg: cfg, wantFail: true},
		{name: "zero total", starts: []float64{0}, total: 0, cfg: cfg, wantFail: true},
		{name: "zero length", starts: []float64{10}, total: 1000, cfg: PlanConfig{LeadSec: 5}, wantFail: true},
		{name: "negative lead", starts: []float64{10}, total: 1000, cfg: PlanConfig{LeadSec: -1, LengthSec: 20}, wantFail: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chapters := make([]Chapter, len(tc.starts))
			for i, s := range tc.starts {
				chapters[i] = Chapter{StartSec: s}
			}
			got, err := PlanWindows(chapters, tc.total, tc.cfg)
			if tc.wantFail {
				if err == nil {
					t.Fatalf("want an error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Every boundary must sit inside a window that the matcher will treat as
// covering it, whatever the merging did.
func TestPlanWindowsCoverEveryBoundary(t *testing.T) {
	chapters := batmanChapters(10)
	chapters = append(chapters, Chapter{StartSec: 105}, Chapter{StartSec: 0}, Chapter{StartSec: 2899})
	wins, err := PlanWindows(chapters, 2900, DefaultPlanConfig())
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	for _, w := range wins {
		for _, i := range w.Boundaries {
			b := chapters[i].StartSec
			if b < w.StartSec || b > w.EndSec {
				t.Errorf("chapter %d at %v is outside its window [%v, %v]", i, b, w.StartSec, w.EndSec)
			}
			if seen[i] {
				t.Errorf("chapter %d is in two windows", i)
			}
			seen[i] = true
		}
	}
	if len(seen) != len(chapters) {
		t.Errorf("%d of %d chapters are in a window", len(seen), len(chapters))
	}
}
