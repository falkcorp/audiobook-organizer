// file: internal/plugins/maintenance/file_intro_book_ids_test.go
// version: 1.0.0
// guid: 6f2d8a41-3c9b-4e7a-9d15-2b8e7c4a0f63
// last-edited: 2026-12-08

package maintenance

import (
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// book_ids confines selection to the named books, while a donor outside them
// still supplies its stored result.
func TestSelectFileIntroWork_BookIDsConfinesSelection(t *testing.T) {
	donor := core("d1", "other", "/lib/other/01.m4b", "h-shared", 1)
	donor.IntroSourceHash = "h-shared"
	cores := []database.BookFileCore{
		core("a1", "a", "/lib/a/01.m4b", "h-a1", 1),
		core("a2", "a", "/lib/a/02.m4b", "h-shared", 2),
		core("b1", "b", "/lib/b/01.m4b", "h-b1", 1),
		core("c1", "c", "/lib/c/01.m4b", "h-c1", 1),
		donor,
	}
	books, err := fileIntroBookFilter([]string{"a", " c "}, "")
	if err != nil {
		t.Fatal(err)
	}
	sel := selectFileIntroWork(cores, fileIntroSelectOpts{onlyMissing: true, books: books, stat: func(string) bool { return true }})
	got := map[string]bool{}
	for _, g := range sel.groups {
		for _, m := range g.Members {
			got[m.FileID] = true
			if m.BookID != "a" && m.BookID != "c" {
				t.Fatalf("selected a file of book %q outside book_ids", m.BookID)
			}
		}
		if g.Hash == "h-shared" && g.DonorFileID != "d1" {
			t.Fatalf("donor outside book_ids not used: %+v", g)
		}
	}
	if len(got) != 3 || !got["a1"] || !got["a2"] || !got["c1"] {
		t.Fatalf("selected %v, want a1 a2 c1", got)
	}
	if sel.eligible != 3 {
		t.Fatalf("eligible=%d, want 3 (only the named books count)", sel.eligible)
	}
}

func TestFileIntroBookFilter_Refusals(t *testing.T) {
	if f, err := fileIntroBookFilter(nil, ""); f != nil || err != nil {
		t.Fatalf("omitted book_ids: got %v, %v; want whole library", f, err)
	}
	for name, tc := range map[string]struct {
		ids   []string
		clear string
		want  string
	}{
		"empty list":     {ids: []string{}, want: "book_ids is empty"},
		"blank id":       {ids: []string{"a", " "}, want: "empty id"},
		"with clear run": {ids: []string{"a"}, clear: "run-1", want: "clear_run_id"},
	} {
		if _, err := fileIntroBookFilter(tc.ids, tc.clear); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err=%v, want %q", name, err, tc.want)
		}
	}
}
