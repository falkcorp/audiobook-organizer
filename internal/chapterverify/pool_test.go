// file: internal/chapterverify/pool_test.go
// version: 1.0.0
// guid: 5a2c8e14-7d90-4b36-a1f7-c3e0d9b82f65
// last-edited: 2026-12-03

package chapterverify

import (
	"math"
	"testing"
)

// Segment times are relative to the clip. A caller that passes book-absolute
// times used to get "no speech" for every boundary with nothing to say why.
func TestSegmentTimesMustBeClipRelative(t *testing.T) {
	win := Window{StartSec: 3590, EndSec: 3610} // a 20 s clip
	chapter := []Chapter{{StartSec: 3600}}
	tests := []struct {
		name    string
		seg     Segment
		wantErr bool
	}{
		{"clip-relative", Segment{Start: 10, End: 12.5, Text: "Chapter One."}, false},
		{"flush with the end of the clip", Segment{Start: 18, End: 20, Text: "Chapter One."}, false},
		{"within the decoder's padding", Segment{Start: 19, End: 20.9, Text: "Chapter One."}, false},
		{"book-absolute times", Segment{Start: 3600, End: 3602.5, Text: "Chapter One."}, true},
		{"past the padding", Segment{Start: 19, End: 21.5, Text: "Chapter One."}, true},
		{"negative start", Segment{Start: -0.5, End: 2, Text: "Chapter One."}, true},
		{"ends before it starts", Segment{Start: 5, End: 4, Text: "Chapter One."}, true},
		{"NaN start", Segment{Start: math.NaN(), End: 4, Text: "Chapter One."}, true},
		{"infinite end", Segment{Start: 1, End: math.Inf(1), Text: "Chapter One."}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := MatchChapters(chapter, []Transcript{{Window: win, Segments: []Segment{tc.seg}}}, DefaultMatchConfig())
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want an error: %v", err, tc.wantErr)
			}
		})
	}

	t.Run("detection validates the same way", func(t *testing.T) {
		_, err := DetectChapters([]Gap{{3598, 3600}}, []Transcript{{Window: win, Segments: []Segment{{Start: 3600, End: 3602, Text: "Chapter One."}}}}, 5000, DefaultDetectConfig())
		if err == nil {
			t.Fatal("want an error")
		}
	})
}

func TestTranscriptWindowsMustBeValidAndDisjoint(t *testing.T) {
	cfg := DefaultMatchConfig()
	one := []Chapter{{StartSec: 100}}
	say := []Segment{{Start: 5, End: 7, Text: "Chapter One."}}
	for name, trs := range map[string][]Transcript{
		"NaN window":      {{Window: Window{StartSec: math.NaN(), EndSec: 20}}},
		"negative window": {{Window: Window{StartSec: -5, EndSec: 20}}},
		"backwards":       {{Window: Window{StartSec: 30, EndSec: 20}}},
		// A retry that transcribed the same stretch twice would give one spoken
		// heading two identities.
		"the same stretch twice": {{Window: Window{StartSec: 95, EndSec: 115}, Segments: say}, {Window: Window{StartSec: 95, EndSec: 115}, Segments: say}},
		"partly overlapping":     {{Window: Window{StartSec: 95, EndSec: 115}}, {Window: Window{StartSec: 110, EndSec: 130}}},
	} {
		if _, err := MatchChapters(one, trs, cfg); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	touching := []Transcript{{Window: Window{StartSec: 95, EndSec: 115}, Segments: say}, {Window: Window{StartSec: 115, EndSec: 135}}}
	if _, err := MatchChapters(one, touching, cfg); err != nil {
		t.Errorf("windows that only touch are fine: %v", err)
	}
}
