// file: internal/regroup/loose_pieces_test.go
// guid: b1335d6a-f125-421f-be74-737eb15f821d

package regroup

import (
	"fmt"
	"strings"
	"testing"
)

func loose(author, name string, n int) ShatterBook {
	return ShatterBook{
		BookID: fmt.Sprintf("%s-%s-%03d", author, name, n), Title: name, DurationSec: 240, FileCount: 1, IsPrimary: true,
		FilePath: fmt.Sprintf("/lib/%s/%s/%s.mp3", author, name, name),
	}
}

func looseSet(author, format string, from, to int) []ShatterBook {
	var out []ShatterBook
	for i := from; i <= to; i++ {
		out = append(out, loose(author, fmt.Sprintf(format, i), i))
	}
	return out
}

func wholeBook(author, title string, sec int) ShatterBook {
	return ShatterBook{BookID: "whole-" + author + title, Title: title, DurationSec: sec, FileCount: 20, IsPrimary: true,
		FilePath: "/lib/" + author + "/" + title + "/01.mp3"}
}

func TestLoosePieces_OneCardPerSet(t *testing.T) {
	const zahn = "Timothy Zahn"
	twice := looseSet(zahn, "Cobra %03d of 020", 1, 20)
	for _, b := range looseSet(zahn, "Cobra %03d of 020", 11, 20) {
		b.BookID += "-copy"
		b.FilePath = strings.Replace(b.FilePath, ".mp3", "_copy1.mp3", 1)
		twice = append(twice, b)
	}
	for _, tc := range []struct {
		name       string
		books      []ShatterBook
		want       string // the action, "" for no card
		reason     string
		members    int
		mayCombine bool
	}{
		{"complete", looseSet(zahn, "Cobra %03d of 020", 1, 20), ActionCombine, "every part is there once", 20, true},
		{"part 1 missing", looseSet(zahn, "Cobra %03d of 020", 2, 20), ActionInsufficientEvidence, "19 of its 20 parts", 19, false},
		{"parts twice", twice, ActionInsufficientEvidence, "10 of them there twice", 30, false},
		{"total cut off", looseSet(zahn, "Elantris %03d of", 1, 20), ActionInsufficientEvidence, "do not say how many", 20, false},
		{"whole copy there", append(looseSet(zahn, "Cobra %03d of 100", 1, 100), wholeBook(zahn, "Cobra - Cobra 01", 24100)),
			ActionInsufficientEvidence, "seems to have the whole book already", 100, false},
		{"another author's book", append(looseSet(zahn, "Cobra %03d of 100", 1, 100), wholeBook("Someone Else", "Cobra", 24100)),
			ActionInsufficientEvidence, "/lib/Someone Else/Cobra", 100, false},
		{"the next volume", append(looseSet(zahn, "Cobra %03d of 100", 1, 100), wholeBook(zahn, "Cobra 02", 24100)),
			ActionCombine, "", 100, true},
		{"much longer book of that name", append(looseSet(zahn, "Cobra %03d of 100", 1, 100), wholeBook(zahn, "Cobra", 90000)),
			ActionInsufficientEvidence, "whole book already", 100, false},
		{"dash form", looseSet(zahn, "%03d-132 EV02 The Protectors War", 1, 20), ActionInsufficientEvidence, "20 of its 132 parts", 20, false},
		{"too few", looseSet(zahn, "Cobra %03d of 020", 1, 4), "", "", 0, false},
		{"no numbered set", looseSet(zahn, "Cobra Book %d", 1, 9), "", "", 0, false},
		{"bitrates", looseSet(zahn, "Blades VR %03d-32k", 1, 9), "", "", 0, false},
	} {
		groups, _ := ClassifyShatteredFolders(tc.books)
		if tc.want == "" {
			if len(groups) != 0 {
				t.Errorf("%s: got a card: %s", tc.name, groups[0].RecommendationReason)
			}
			continue
		}
		if len(groups) != 1 {
			t.Errorf("%s: %d cards, want 1", tc.name, len(groups))
			continue
		}
		g := groups[0]
		if g.RecommendedAction != tc.want || len(g.Members) != tc.members || !strings.Contains(g.RecommendationReason, tc.reason) {
			t.Errorf("%s: %s, %d members, %q", tc.name, g.RecommendedAction, len(g.Members), g.RecommendationReason)
		}
		if (g.JoinRefused == "") != tc.mayCombine {
			t.Errorf("%s: JoinRefused = %q", tc.name, g.JoinRefused)
		}
		if tc.want == ActionCombine {
			for i, m := range g.Members {
				if m.TrackNumber != i+1 || !strings.Contains(m.Title, fmt.Sprintf("%03d of", i+1)) {
					t.Fatalf("%s: member %d is %q, track %d", tc.name, i, m.Title, m.TrackNumber)
				}
			}
		}
	}
}

func TestLoosePieces_KeepsBooksApart(t *testing.T) {
	books := append(looseSet("Gregory Benford", "Furious Gulf %03d of 010", 1, 10), looseSet("J. N. Chaney", "Furious Gulf %03d of 010", 1, 10)...)
	books = append(books, looseSet("Rob", "Throne Hunters 2 %03d of 010", 1, 10)...)
	books = append(books, looseSet("Rob", "Throne Hunters 3 %03d of 010", 1, 10)...)
	groups, _ := ClassifyShatteredFolders(books)
	if len(groups) != 4 {
		t.Fatalf("%d cards, want 4", len(groups))
	}
	refs := map[string]bool{}
	for _, g := range groups {
		refs[g.FolderRef] = true
		if len(g.Members) != 10 {
			t.Errorf("%s has %d members, want 10", g.FolderRef, len(g.Members))
		}
	}
	if len(refs) != 4 {
		t.Errorf("cards share a folder ref: %v", refs)
	}
}

func TestLoosePieces_CDTags(t *testing.T) {
	var books []ShatterBook
	for cd := 1; cd <= 8; cd++ {
		for n := 1; n <= 3; n++ {
			b := loose("Unknown Author", fmt.Sprintf("Track%02d", n), cd)
			b.FilePath = fmt.Sprintf("/lib/Unknown Author/Track%02d-%d/Track%02d.mp3", n, cd, n)
			b.TagTitle = fmt.Sprintf("Isaac Asimov - Foundation - Book 03 - Second Foundation Cd%d Of 8%02d", cd, n)
			if cd > 6 {
				b.TagTitle = fmt.Sprintf("Isaac Asimov-(f05) The Second Foundation cd%d Of 8%02d", cd, n)
			}
			books = append(books, b)
		}
	}
	whole := wholeBook("Isaac Asimov", "Second Foundation", 26640)
	groups, _ := ClassifyShatteredFolders(append(books, whole))
	if len(groups) != 1 || len(groups[0].Members) != 24 {
		t.Fatalf("%d cards, want one with all 24 pieces", len(groups))
	}
	if g := groups[0]; !strings.Contains(g.RecommendationReason, "/lib/Isaac Asimov/Second Foundation") {
		t.Errorf("the whole copy is not named: %q", g.RecommendationReason)
	}
}

func TestLoosePieces_NamesTheLikeliestWholeCopy(t *testing.T) {
	doubled := wholeBook("Unknown Author", "Annie on My Mind", 78120)
	right := wholeBook("Nancy Garden", "Annie On My Mind", 26080)
	hidden := right
	hidden.BookID, hidden.IsPrimary, hidden.FilePath = "a-hidden", false, "/lib/Nancy Garden/old/01.mp3"
	books := append(looseSet("Unknown Author", "Annie on My Mind %d of 6", 2, 6), doubled, hidden, right)
	for i := range 5 {
		books[i].DurationSec = 4330
	}
	groups, _ := ClassifyShatteredFolders(books)
	if len(groups) != 1 || !strings.Contains(groups[0].RecommendationReason, "/lib/Nancy Garden/Annie On My Mind ") {
		t.Fatalf("%d cards: %+v", len(groups), groups)
	}
}

func TestLoosePieces_CutOffTitle(t *testing.T) {
	books := append(looseSet("S. M. Stirling", "%03d-139 EV03 A Meeting at Corvall", 2, 99),
		looseSet("S. M. Stirling", "%03d-139 EV03 A Meeting at Corval", 100, 139)...)
	books = append(books, wholeBook("S. M. Stirling", "EV03 A Meeting at Corvallis", 33360))
	groups, _ := ClassifyShatteredFolders(books)
	if len(groups) != 1 || len(groups[0].Members) != 138 || !strings.Contains(groups[0].RecommendationReason, "whole book already") {
		t.Fatalf("%d cards, want one that names the whole copy", len(groups))
	}
}

func TestLoosePieces_TitleIsTheAuthor(t *testing.T) {
	var books []ShatterBook
	for i, folder := range []string{"Horizon Storms", "Kevin J Anderson", "Horizon Storms", "Kevin J Anderson", "Horizon Storms", "Horizon Storms"} {
		b := loose(folder, fmt.Sprintf("%03d-299 Kevin J Anderson", i+2), i)
		b.OriginalName = b.Title + " - Horizon Storms.mp3"
		books = append(books, b)
	}
	whole := wholeBook("Unknown Author", "Horizon Storms", 67093)
	other := wholeBook("Kevin J. Anderson", "Hidden Empire", 70000)
	groups, _ := ClassifyShatteredFolders(append(books, whole, other))
	if len(groups) != 1 || len(groups[0].Members) != 6 || groups[0].SurvivorTitle != "Horizon Storms" ||
		!strings.Contains(groups[0].RecommendationReason, "/lib/Unknown Author/Horizon Storms") {
		t.Fatalf("%d cards: %+v", len(groups), groups)
	}
}
