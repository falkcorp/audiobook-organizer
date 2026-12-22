// file: internal/server/handlers/dedup/keep_choice_internal_test.go
// guid: e9e3a52c-c894-415e-8ac8-9a800cba2f69

package deduphandler

import (
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

func kcBook(id string, organized bool) *database.Book {
	state := "imported"
	if organized {
		state = "organized"
	}
	return &database.Book{ID: id, Title: "T", LibraryState: &state}
}

func inLib(s versionprimary.Signals) versionprimary.Signals {
	s.Live, s.AllUnderRoot = true, true
	return s
}

var (
	m4bChapters = versionprimary.Signals{ActiveFiles: 1, SingleM4B: true, Chapters: 24, ChapterSource: versionprimary.ChapterSourceTable}
	m4bUnknown  = versionprimary.Signals{ActiveFiles: 1, SingleM4B: true, ChapterSource: versionprimary.ChapterSourceUnknown}
	mp3Set      = versionprimary.Signals{ActiveFiles: 12}
)

var kcPair = database.DedupCandidate{ID: 9, EntityType: "book", EntityAID: "A", EntityBID: "B"}

// Chapters beat metadata: A has an ASIN and every field, B is a bare row with
// a 24-chapter m4b. B is kept and the card says why in words.
func TestDecideKeep_ChaptersBeatMetadata(t *testing.T) {
	a := kcBook("A", true)
	a.ASIN, a.Narrator, a.Description = new("B0TEST"), new("N"), new("D")
	got := decideKeep(kcPair, []versionprimary.Member{
		{Book: a, Signals: inLib(m4bUnknown)},
		{Book: kcBook("B", true), Signals: inLib(m4bChapters)},
	})
	if got.KeepID != "B" || got.Side != "b" || got.Held {
		t.Fatalf("got %+v, want keep B", got)
	}
	if !strings.Contains(got.Why, "24 chapters") || !strings.Contains(got.Why, "chapter count unknown") {
		t.Fatalf("why = %q, want both sides described", got.Why)
	}
	if got.B.Chapters != 24 || got.B.Content != "m4b_with_chapters" || got.A.ChapterSource != "unknown" {
		t.Fatalf("facts = %+v / %+v", got.A, got.B)
	}
}

// Same kind of audio: metadata decides.
func TestDecideKeep_SameTierMetadataDecides(t *testing.T) {
	b := kcBook("B", true)
	authorID := 7
	b.AuthorID = &authorID
	got := decideKeep(kcPair, []versionprimary.Member{
		{Book: kcBook("A", true), Signals: inLib(mp3Set)},
		{Book: b, Signals: inLib(mp3Set)},
	})
	if got.KeepID != "B" || !strings.Contains(got.Why, "fuller metadata") {
		t.Fatalf("got %+v, want keep B on metadata", got)
	}
}

// The better copy outside the library is never silently crowned over the
// library copy, and never silently dropped either: the pair is held.
func TestDecideKeep_BetterCopyOutsideLibraryIsHeld(t *testing.T) {
	got := decideKeep(kcPair, []versionprimary.Member{
		{Book: kcBook("A", true), Signals: inLib(mp3Set)},
		{Book: kcBook("B", false), Signals: inLib(m4bChapters)},
	})
	if !got.Held || got.KeepID != "" {
		t.Fatalf("got %+v, want held", got)
	}
	if !strings.Contains(got.Why, "B has the better audio") || !strings.Contains(got.Why, "not organized") {
		t.Fatalf("why = %q", got.Why)
	}
}

// Neither book in the library: still name the better copy, and say so.
func TestDecideKeep_NeitherInLibraryStillPicks(t *testing.T) {
	got := decideKeep(kcPair, []versionprimary.Member{
		{Book: kcBook("A", false), Signals: inLib(m4bChapters)},
		{Book: kcBook("B", false), Signals: inLib(mp3Set)},
	})
	if got.Held || got.KeepID != "A" || !strings.Contains(got.Why, "Neither copy is an organized library copy") {
		t.Fatalf("got %+v, want keep A with the not-in-library note", got)
	}
}

// Each case is a pair the 2026-12-22 check of the live list found the pick keeping
// the fragment of, plus the look-alikes that must still get a pick.
func TestDecideKeep_FragmentIsHeld(t *testing.T) {
	part := func(present, lost, sec int) versionprimary.Signals {
		return inLib(versionprimary.Signals{ActiveFiles: present, FilesLost: lost, PresentSec: sec})
	}
	m4b := func(lost, sec int) versionprimary.Signals {
		s := inLib(m4bChapters)
		s.FilesLost, s.PresentSec = lost, sec
		return s
	}
	for name, tc := range map[string]struct {
		a, b versionprimary.Signals
		held string // text of the reason, "" = a pick is made
		keep string
	}{
		"one surviving m4b against the whole set":  {part(5, 0, 20040), m4b(1, 5640), "B has 1 of its 2 files left, 1h 34m of audio against 5h 34m in A", ""},
		"three of 31 chapters":                     {part(3, 28, 600), part(2, 0, 84600), "A has 3 of its 31 files left", ""},
		"fragment of unknown length":               {part(1, 14, 0), part(14, 0, 15600), "may be a fragment of B", ""},
		"m4b made from mp3s whose rows are left":   {m4b(40, 36000), part(12, 0, 36100), "", "A"},
		"other side has no files at all":           {part(1, 1, 5280), inLib(versionprimary.Signals{FilesLost: 1}), "", "A"},
		"a few chapters missing is not a fragment": {part(26, 1, 80000), m4b(0, 81000), "", "B"},
	} {
		got := decideKeep(kcPair, []versionprimary.Member{{Book: kcBook("A", true), Signals: tc.a}, {Book: kcBook("B", true), Signals: tc.b}})
		if got.Held != (tc.held != "") || got.KeepID != tc.keep || !strings.Contains(got.Why, tc.held) {
			t.Errorf("%s: got %+v", name, got)
		}
	}
}

func TestDecideKeep_WhyDescribesEachSide(t *testing.T) {
	b := kcBook("B", true)
	b.AuthorID = new(7)
	other := mp3Set
	other.ActiveFiles = 63
	got := decideKeep(kcPair, []versionprimary.Member{
		{Book: kcBook("A", true), Signals: inLib(mp3Set)},
		{Book: b, Signals: inLib(other)},
	})
	if got.Why != "Keep B: B is 63 separate files and A is 12 separate files; B has fuller metadata." {
		t.Fatalf("why = %q", got.Why)
	}
}
