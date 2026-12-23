// file: internal/regroup/same_book_test.go
// guid: ab7ccfc5-d832-4843-9f87-935bdf58e284

package regroup

import "testing"

func TestSameBook_LinkedTitles(t *testing.T) {
	book := func(title string, sec int) ShatterBook {
		return ShatterBook{Title: title, FilePath: "/lib/" + title + "/" + title + ".m4b", DurationSec: sec}
	}
	card := func(title string) []ShatterBook { return []ShatterBook{book(title, 36000), book(title, 36001)} }
	for _, tc := range []struct {
		card, linked string
		sec          int
		want         bool
	}{
		{"Eden's Gate", "Eden's Gate: A LitRPG Adventure (Unabridged)", 36000, true},
		{"Tower of Ancients", "read by narrator", 36000, true},
		{"No Echo", "Hanne Wilhelmsen 6: No Echo", 36000, true},
		{"Lycan Fallout 3: End of Age", "Lycan Fallout 03 - End of Age", 36000, true},
		{"Wild Era 2", "Wild Era 2_copy4", 36000, true},
		{"Valens Legacy Pack 2", "Publisher's Pack 3 (Unabridged)", 36000, false},
		{"Mine", "read by narrator", 36100, false},
		{"Mine", "Mine", 72000, false},
		{"Mine", "Mine", 0, false},
	} {
		if got := SameBook(card(tc.card), []ShatterBook{book(tc.linked, tc.sec)}); got != tc.want {
			t.Errorf("SameBook(%q, linked %q at %d s) = %v, want %v", tc.card, tc.linked, tc.sec, got, tc.want)
		}
	}
}
