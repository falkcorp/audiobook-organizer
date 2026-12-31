// file: internal/versionprimary/fragment_test.go
// guid: eb4ce4a8-601a-482c-aa65-483e4d3e1144

package versionprimary

import (
	"strings"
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
		{"scrap beside a copy that lost files too", m4b(1632, 41, 61614, false), set(14821), 0, "B"},
		{"one whole book beside six lost ones", m4b(12*h, 6, 82*h, false), set(70 * h), 0, "A"},
		{"abridged m4b made from its mp3s", m4b(3*h, 20, 6*h, false), set(10 * h), 0, "A"},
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
	a.IsPrimaryVersion, b.IsPrimaryVersion = new(true), new(false)
	elect := func() Decision {
		return Elect([]Member{{Book: a, Signals: frag}, {Book: b, Signals: whole}, {Book: (*database.Book)(nil)}})
	}
	if d := elect(); d.Kind != DecisionHeld || d.HoldReason != HoldBetterCopyNotInLibrary || d.WinnerID != "" {
		t.Fatalf("got %+v, want held", d)
	}
	// Held with no primary now would leave the book listed nowhere.
	a.IsPrimaryVersion = new(false)
	if d := elect(); d.WinnerID != "A" || d.Kind != DecisionElect {
		t.Fatalf("no primary now: got %+v, want A elected", d)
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

// A copy with files lost and no known length is no better than the fragment
// beside it, so it does not take the primary from it.
func TestElect_UnknownLengthBesideAFragmentIsNotWhole(t *testing.T) {
	frag := good(TierOther)
	frag.ActiveFiles, frag.FilesLost, frag.PresentSec, frag.AudioSec, frag.AudioPartial = 26, 11, 13*3600, 19*3600, false
	unknown := good(TierOther)
	unknown.ActiveFiles, unknown.FilesLost, unknown.BitrateKbps = 26, 11, 320
	whole := good(TierOther)
	whole.PresentSec, whole.AudioSec = 19*3600, 19*3600
	a, b, c := organizedBook("A", t0), organizedBook("B", t0), organizedBook("C", t0)
	a.IsPrimaryVersion, b.IsPrimaryVersion, c.IsPrimaryVersion = new(true), new(false), new(false)
	c.LibraryState = new("organized_source")
	d := Elect([]Member{{Book: a, Signals: frag}, {Book: b, Signals: unknown}, {Book: c, Signals: whole}})
	if d.Kind != DecisionHeld {
		t.Fatalf("got %+v, want held", d)
	}
}

func TestLostOnlyRepeats(t *testing.T) {
	rows := func(present, lost []int) []database.BookFile {
		var out []database.BookFile
		for _, s := range present {
			out = append(out, database.BookFile{Duration: new(s)})
		}
		for _, s := range lost {
			out = append(out, database.BookFile{Duration: new(s), Missing: true})
		}
		return out
	}
	for _, tc := range []struct {
		name          string
		present, lost []int
		want          bool
	}{
		{"second copies lost", []int{4100, 4250, 3900}, []int{4101, 3900}, true},
		{"second copy encoded 6 s longer", []int{4579, 3846}, []int{4573, 3846}, true},
		{"a part lost", []int{4100, 4250}, []int{4100, 3900}, false},
		{"equal parts", []int{1800, 1800}, []int{1800, 1800, 1800}, false},
		{"lost length unknown", []int{4100}, []int{0}, false},
		{"nothing lost", []int{4100}, nil, false},
	} {
		if got := lostOnlyRepeats(rows(tc.present, tc.lost)); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// 1 of 19 files, 11 seconds, is all the library has: listing it as the book is
// worse than the hold, which names the whole copy that needs organizing.
func TestElect_ScrapIsHeldEvenWithoutAPrimary(t *testing.T) {
	scrap := good(TierOther)
	scrap.PresentSec, scrap.FilesLost, scrap.AudioSec = 11, 18, 29105
	whole := good(TierOther)
	whole.ActiveFiles, whole.PresentSec, whole.AudioSec = 19, 29096, 29096
	a, b := organizedBook("A", t0), organizedBook("B", t0)
	b.LibraryState = new("organized_source")
	a.IsPrimaryVersion, b.IsPrimaryVersion = new(false), new(false)
	d := Elect([]Member{{Book: a, Signals: scrap}, {Book: b, Signals: whole}})
	if d.Kind != DecisionHeld || d.HoldReason != HoldBetterCopyNotInLibrary || d.WinnerID != "" {
		t.Fatalf("got %+v, want held", d)
	}
	if !strings.Contains(d.Reason, "B cannot be listed: ") {
		t.Errorf("reason %q does not say why B is not listed", d.Reason)
	}
}
