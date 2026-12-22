// file: internal/server/handlers/abs/item_fidelity_internal_test.go
// guid: 7cd1d226-d7db-4a9e-a00e-d7777bf1fe25

package abs

import (
	"errors"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
)

func fileViews(secs ...float64) []fileView {
	out := make([]fileView, len(secs))
	for i, s := range secs {
		out[i] = fileView{DurationSec: s}
		out[i].File.Title = string(rune('A' + i))
	}
	return out
}

func chapterSet(source string, ends ...float64) []database.Chapter {
	out := make([]database.Chapter, len(ends))
	start := 0.0
	for i, e := range ends {
		out[i] = database.Chapter{ID: i, StartSec: start, EndSec: e, Title: "stored", Source: source}
		start = e
	}
	return out
}

// TestLoadChapters_StoredSetMustFitTheFiles pins that a chapter set left over
// from before a combine, a split or a restore is not served.
func TestLoadChapters_StoredSetMustFitTheFiles(t *testing.T) {
	cases := []struct {
		name   string
		stored []database.Chapter
		files  []fileView
		keep   bool
	}{
		{"combined: embedded set covers only the first file", chapterSet(chaptersource.Embedded, 300, 600), fileViews(600, 600, 600), false},
		{"split: set runs past the file left behind", chapterSet(chaptersource.Synthesized, 600, 1200, 1800), fileViews(600), false},
		{"split: embedded set runs past the file", chapterSet(chaptersource.Embedded, 3000, 9000), fileViews(4000), false},
		{"one per file: rebuilt on the track offsets", chapterSet(chaptersource.Synthesized, 600.4, 1200.9), fileViews(600, 600), false},
		{"legacy one per file", chapterSet("", 600.4, 1200.9), fileViews(600, 600), false},
		{"legacy set with its own markers", chapterSet("", 300, 700, 1200), fileViews(600, 600), true},
		{"provider set on a multi-file book", chapterSet(chaptersource.Provider("audnexus"), 300, 700, 1201), fileViews(600, 600), true},
		{"single file, embedded", chapterSet(chaptersource.Embedded, 300, 600.5), fileViews(600), true},
		{"single file, markers stop early", chapterSet(chaptersource.Embedded, 300, 600), fileViews(3000), true},
		{"single file made from parts keeps their chapters", chapterSet(chaptersource.Synthesized, 600, 1200), fileViews(1200), true},
		{"unknown track length cannot be judged", chapterSet(chaptersource.Embedded, 300), fileViews(600, 0), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{chapters: fixedChapterStore{chapters: tc.stored}}
			got := h.loadChapters("bk", tc.files)
			if kept := got[0].Title == "stored"; kept != tc.keep {
				t.Fatalf("stored set served = %v, want %v (got %+v)", kept, tc.keep, got)
			}
			if tc.keep {
				return
			}
			if len(got) != len(tc.files) {
				t.Fatalf("%d chapters for %d files", len(got), len(tc.files))
			}
			start := 0.0
			for i := range got {
				if got[i].StartSec != start {
					t.Errorf("chapter %d starts at %v, its track at %v", i, got[i].StartSec, start)
				}
				start += tc.files[i].DurationSec
			}
		})
	}
}

func TestSeriesSequence(t *testing.T) {
	i := func(n int) *int { return &n }
	s := func(v string) *string { return &v }
	cases := []struct {
		seq  *int
		raw  *string
		want string
	}{
		{nil, nil, ""},
		{i(0), nil, ""},
		{i(0), s("0"), "0"},
		{i(3), nil, "3"},
		{nil, s("1.5"), "1.5"},
		{i(1), s("1.5"), "1.5"},
		{i(7), s("1.5"), "1.5"}, // an apply of a decimal leaves the old int
		{i(4), s("3"), "4"},     // the int was edited later
		{i(2), s("2.0"), "2"},
		{nil, s("1-3"), "1-3"},
		{i(1), s("1 - 3"), "1-3"},
		{i(5), s("1-3"), "5"},
		{i(2), s("Book 2"), "2"},
		{nil, s("NaN"), ""},
		{nil, s(" "), ""},
	}
	for _, tc := range cases {
		got, _ := seriesSequence(&database.Book{SeriesSequence: tc.seq, SeriesPositionRaw: tc.raw})
		text := ""
		if got != nil {
			text = *got
		}
		if text != tc.want {
			t.Errorf("seq=%v raw=%v: got %q want %q", deref(tc.seq), deref(tc.raw), text, tc.want)
		}
	}
}

func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestMetadata_SubtitleAndAbridged(t *testing.T) {
	sub, yes := "A Novella", true
	h := &Handler{}
	full := h.metadata(&itemView{Book: &database.Book{Title: "T", Subtitle: &sub, Abridged: &yes}})
	if full.Subtitle == nil || *full.Subtitle != sub || !full.Abridged {
		t.Errorf("subtitle=%v abridged=%v, want %q and true", full.Subtitle, full.Abridged, sub)
	}
	blank := " "
	bare := h.metadata(&itemView{Book: &database.Book{Title: "T", Subtitle: &blank}})
	if bare.Subtitle != nil || bare.Abridged {
		t.Errorf("subtitle=%v abridged=%v, want null and false", bare.Subtitle, bare.Abridged)
	}
}

func TestSeriesWithBooks(t *testing.T) {
	series := []database.Series{{ID: 1, Name: "Empty"}, {ID: 2, Name: "Kept"}}
	by := map[int]seriesBooksBuilt{2: {bookIDs: []string{"b"}}}
	h := &Handler{}
	if got := h.seriesWithBooks(audience.Everything, series, by, nil); len(got) != 1 || got[0].ID != 2 {
		t.Errorf("got %+v, want only series 2", got)
	}
	fail := errors.New("down")
	if got := h.seriesWithBooks(audience.Everything, series, nil, fail); len(got) != 2 {
		t.Errorf("unreadable grouping: got %d series, want both", len(got))
	}
	for _, aud := range audience.All {
		if aud == audience.Everything {
			continue
		}
		if got := h.seriesWithBooks(aud, series, nil, fail); len(got) != 0 {
			t.Errorf("restricted audience got series names it may not see: %+v", got)
		}
	}
}
