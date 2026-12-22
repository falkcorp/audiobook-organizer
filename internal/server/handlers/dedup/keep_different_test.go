// file: internal/server/handlers/dedup/keep_different_test.go
// guid: 9afe63ba-9156-4b6c-a03c-601c74b30ac9

package deduphandler

import (
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// The cases are the real pairs of the 2026-12-22 check, by their file rows'
// lengths in minutes.
func TestDecideKeep_DifferentBooks(t *testing.T) {
	side := func(min, books int, partial bool) versionprimary.Signals {
		return versionprimary.Signals{Live: true, ActiveFiles: 1, AudioSec: min * 60, PresentSec: min * 60,
			SeparateBooks: books, AudioPartial: partial}
	}
	for _, tc := range []struct {
		name string
		a, b versionprimary.Signals
		want string // part of the hold text, "" = a pick
	}{
		{"same length", side(673, 0, false), side(673, 0, false), ""},
		{"one file counted twice", side(1544, 0, false), side(772, 0, false), ""},
		{"three times", side(1877, 0, false), side(625, 0, false), ""},
		{"no lengths known", side(0, 0, false), side(0, 0, false), ""},
		{"one length unknown", side(700, 0, false), side(0, 0, false), ""},
		{"box set in one file and in three", side(1662, 0, false), side(1660, 3, false), ""},
		{"catch-all row", side(784, 0, false), side(26282, 0, true), "B holds at least 438h 02m of audio and A holds 13h 04m"},
		{"two books against a catch-all", side(1188, 2, false), side(66612, 0, true), "A holds 2 different books"},
		{"two books twice as long as one", side(1200, 2, false), side(600, 0, false), "A holds 2 different books"},
		{"different recordings", side(2733, 0, false), side(527, 0, true), "A holds 45h 33m of audio and B holds at least 8h 47m"},
		{"twice, but a length is unknown", side(1200, 0, true), side(600, 0, false), "look like different books"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cand := database.DedupCandidate{EntityType: "book", EntityAID: "a", EntityBID: "b"}
			k := decideKeep(cand, []versionprimary.Member{
				{Book: &database.Book{ID: "a"}, Signals: tc.a},
				{Book: &database.Book{ID: "b"}, Signals: tc.b},
			})
			if tc.want == "" {
				if k.DifferentBooks || k.Held || k.KeepID == "" {
					t.Fatalf("want a pick, got %+v", k)
				}
				return
			}
			if !k.Held || !k.DifferentBooks || k.KeepID != "" || !strings.Contains(k.Why, tc.want) {
				t.Fatalf("want held with %q, got %+v", tc.want, k)
			}
		})
	}
}

// Elect ranks a proven fragment below the whole copy even when most of its
// files are left; the pair is held with the fragment's reason, not a pick.
func TestDecideKeep_FragmentWithMostFilesLeft(t *testing.T) {
	cand := database.DedupCandidate{EntityType: "book", EntityAID: "a", EntityBID: "b"}
	k := decideKeep(cand, []versionprimary.Member{
		{Book: &database.Book{ID: "a"}, Signals: versionprimary.Signals{Live: true, ActiveFiles: 5, FilesLost: 3, PresentSec: 7200, AudioSec: 20600, AudioPartial: true}},
		{Book: &database.Book{ID: "b"}, Signals: versionprimary.Signals{Live: true, ActiveFiles: 5, PresentSec: 20640, AudioSec: 20640}},
	})
	if !k.Held || !strings.Contains(k.Why, "A has 5 of its 8 files left") {
		t.Fatalf("want held as a fragment, got %+v", k)
	}
}
