// file: internal/versionprimary/fragment_test.go
// guid: eb4ce4a8-601a-482c-aa65-483e4d3e1144

package versionprimary

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestElect_FragmentRanksBelowTheWholeCopy(t *testing.T) {
	const h = 3600
	// A is one m4b with chapters: present seconds, rows lost, recorded total.
	m4b := func(present, lost, total int, partial bool) Signals {
		s := good(TierM4BChapters)
		s.PresentSec, s.FilesLost, s.AudioSec, s.AudioPartial = present, lost, total, partial
		return s
	}
	set := func(sec int) Signals {
		s := good(TierOther)
		s.PresentSec, s.AudioSec = sec, sec
		return s
	}
	several := set(30 * h)
	several.SeparateBooks = 3
	for _, tc := range []struct {
		name    string
		a, b    Signals
		audible int // A's Audible runtime in minutes
		want    string
	}{
		{"last m4b of a set, lost lengths known", m4b(3*h, 4, 15*h, false), set(15 * h), 0, "B"},
		{"last m4b of a set, lost lengths unknown", m4b(3*h, 4, 3*h, true), set(16 * h), 0, "B"},
		{"m4b made from the mp3s it replaced", m4b(10*h, 20, 20*h, false), set(10 * h), 0, "A"},
		{"made from mp3s, other is a longer edition", m4b(10*h, 20, 20*h, false), set(13 * h), 0, "A"},
		{"lost lengths unknown, holds over half", m4b(10*h, 20, 10*h, true), set(13 * h), 0, "A"},
		{"right length by Audible", m4b(3*h, 4, 3*h, true), set(16 * h), 180, "A"},
		{"other counts the audio twice", m4b(8*h, 9, 16*h, false), set(16 * h), 0, "A"},
		{"other holds several books", m4b(9*h, 9, 9*h, true), several, 0, "A"},
		{"most files left, most audio lost", func() Signals {
			s := m4b(2*h-600, 3, 6*h, true)
			s.ActiveFiles, s.SingleM4B, s.BitrateKbps = 5, false, 320
			return s
		}(), set(6*h - 60), 0, "B"},
		{"nothing lost", m4b(3*h, 0, 3*h, false), set(16 * h), 0, "A"},
		{"lengths unknown", m4b(0, 4, 0, true), set(16 * h), 0, "A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := organizedBook("A", t0), organizedBook("B", t0)
			if tc.audible > 0 {
				a.AudibleRuntimeMin = &tc.audible
			}
			ms := []Member{{Book: a, Signals: tc.a}, {Book: b, Signals: tc.b}}
			if d := Elect(ms); d.WinnerID != tc.want {
				t.Fatalf("Elect winner %q, want %q: %+v", d.WinnerID, tc.want, d)
			}
			if best, _ := BestLive(ms); best.BookID != tc.want {
				t.Fatalf("BestLive %q, want %q", best.BookID, tc.want)
			}
		})
	}
}

// The library holds only the fragment: crowning it would hide that the whole
// copy exists. A whole copy that is gone changes nothing.
func TestElect_FragmentInTheLibraryHoldsForTheWholeCopyOutside(t *testing.T) {
	frag := good(TierM4BChapters)
	frag.PresentSec, frag.FilesLost, frag.AudioSec = 3600, 4, 5*3600
	whole := good(TierOther)
	whole.PresentSec, whole.AudioSec = 5*3600, 5*3600
	a, b := organizedBook("A", t0), organizedBook("B", t0)
	b.LibraryState = new("imported")
	elect := func() Decision {
		return Elect([]Member{{Book: a, Signals: frag}, {Book: b, Signals: whole}, {Book: (*database.Book)(nil)}})
	}
	if d := elect(); d.Kind != DecisionHeld || d.HoldReason != HoldBetterCopyNotInLibrary || d.WinnerID != "" {
		t.Fatalf("got %+v, want held", d)
	}
	whole.Live = false
	if d := elect(); d.WinnerID != "A" {
		t.Fatalf("whole copy not live: got %+v, want A", d)
	}
	whole.Live, whole.FilesMissingOnDisk = true, 1
	if d := elect(); d.WinnerID != "A" {
		t.Fatalf("whole copy off disk: got %+v, want A", d)
	}
}
