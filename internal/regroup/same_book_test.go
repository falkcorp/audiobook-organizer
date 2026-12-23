// file: internal/regroup/same_book_test.go
// guid: ab7ccfc5-d832-4843-9f87-935bdf58e284

package regroup

import (
	"fmt"
	"testing"
)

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

// recordings are whole books in separate folders, joined by one iTunes album.
func recordings(tagA, tagB, titleA, titleB string, secA, secB int) []ShatterBook {
	mk := func(id, tag, title string, sec int) ShatterBook {
		return ShatterBook{BookID: id, FilePath: "/lib/" + id + "/" + id + ".m4b", ITunesPath: `W:\Audiobooks\Album\` + id + ".m4b",
			TagTitle: tag, Title: title, DurationSec: sec, FileCount: 1, IsPrimary: true}
	}
	return []ShatterBook{mk("first", tagA, titleA, secA), mk("second", tagB, titleB, secB)}
}

func TestOneRecordingInTwoFolders(t *testing.T) {
	const h = 36000
	for _, tc := range []struct {
		name  string
		books []ShatterBook
		want  string
	}{
		{"same tag, titles share a word", recordings("Deadeye Dick", "Deadeye Dick", "Deadeye Dick", "Kurt Vonnegut - Deadeye Dick", h, h+1), ActionVersionGroup},
		{"same title, no tag", recordings("", "", "Deadeye Dick", "Deadeye Dick", h, h), ActionVersionGroup},
		{"tag is the series, titles hold other numbers", recordings("Saga", "Saga", "Saga Quest 2", "Saga Quest 3", h, h), ActionInsufficientEvidence},
		{"one title is junk", recordings("Drizzt: Exile", "Drizzt: Exile", "Exile", "Unknown Author", h, h), ActionVersionGroup},
		{"titles are only numbers", recordings("Saga", "Saga", "Book 3", "Book 4", h, h), ActionInsufficientEvidence},
		{"same number written two ways", recordings("Hero", "Hero", "False Hero Vol. 06", "The False Hero, Volume 6", h, h), ActionVersionGroup},
		{"a number in words", recordings("Super", "Super", "Super Powereds: Year Two", "Super Powereds: Year 3", h, h), ActionInsufficientEvidence},
		{"only one title is numbered", recordings("Tower", "Tower", "Tower Apocalypse", "Tower Apocalypse 4", h, h), ActionInsufficientEvidence},
		{"tag agrees, titles share nothing", recordings("Saga", "Saga", "Shadowstorm", "Twilight of the Gods", h, h), ActionInsufficientEvidence},
		{"titles share only a common word", recordings("Saga", "Saga", "Shadowstorm Unabridged", "Twilight Unabridged", h, h), ActionInsufficientEvidence},
		{"three seconds apart", recordings("Deadeye Dick", "Deadeye Dick", "Deadeye Dick", "Deadeye Dick", h, h+3), ActionInsufficientEvidence},
		{"chapters", recordings("Deadeye Dick", "Deadeye Dick", "Deadeye Dick", "Deadeye Dick", 600, 600), ActionInsufficientEvidence},
		{"one length unknown", recordings("Deadeye Dick", "Deadeye Dick", "Deadeye Dick", "Deadeye Dick", h, 0), ActionInsufficientEvidence},
	} {
		groups, _ := ClassifyShatteredFolders(tc.books)
		if len(groups) != 1 {
			t.Fatalf("%s: %d groups, want 1", tc.name, len(groups))
		}
		if got := groups[0].RecommendedAction; got != tc.want {
			t.Errorf("%s: %s (%s), want %s", tc.name, got, groups[0].RecommendationReason, tc.want)
		}
		if ok := SameBook(tc.books, nil); (tc.want == ActionVersionGroup) && !ok {
			t.Errorf("%s: the card suggests linking but the apply would refuse", tc.name)
		}
	}
}

func TestFilesGone_NoCard(t *testing.T) {
	chapters := func(gone int) []ShatterBook {
		var out []ShatterBook
		for i := range 5 {
			out = append(out, ShatterBook{BookID: fmt.Sprintf("b%d", i), FilePath: fmt.Sprintf("/lib/A/Dune/%02d Dune.mp3", i+1),
				DurationSec: 600, FileCount: 1, IsPrimary: true, NoFile: i < gone})
		}
		return out
	}
	for gone, want := range map[int]int{0: 1, 3: 1, 4: 0, 5: 0} {
		groups, st := ClassifyShatteredFolders(chapters(gone))
		if len(groups) != want || st.FilesGone != 1-want {
			t.Errorf("%d of 5 files gone: %d groups, FilesGone %d; want %d groups", gone, len(groups), st.FilesGone, want)
		}
		if want == 1 && groups[0].Members == nil {
			t.Errorf("%d gone: members missing", gone)
		}
	}
	groups, _ := ClassifyShatteredFolders(chapters(1))
	if len(groups) != 1 || len(groups[0].Members) != 5 {
		t.Error("a set with one file gone must keep that member on the card")
	}
}
