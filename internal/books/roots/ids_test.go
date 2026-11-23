// file: internal/books/roots/ids_test.go
// version: 0.1.0
// guid: 664662dc-903f-46b9-9d44-a69850387c5a
// last-edited: 2026-11-20

package roots_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/library"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
)

func TestImportPathID_RoundTripAndRefusals(t *testing.T) {
	for _, n := range []int{0, 1, 7, 42, 1000} {
		id := roots.RootIDFor(n)
		got, ok := roots.ImportPathID(id)
		if !ok || got != n {
			t.Errorf("ImportPathID(%q) = %d, %v; want %d, true", id, got, ok, n)
		}
	}
	for _, id := range []library.RootID{"books-library", "import-", "import-007", "import--1", "import-1a", "dl-qbit-1", "", "import-1-2"} {
		if n, ok := roots.ImportPathID(id); ok {
			t.Errorf("ImportPathID(%q) = %d, true; want false", id, n)
		}
	}
}

func TestNextImportN(t *testing.T) {
	cases := []struct {
		name string
		ids  []library.RootID
		want int
	}{
		{"none", nil, 1},
		{"books-library only", []library.RootID{"books-library"}, 1},
		{"above the highest", []library.RootID{"import-1", "import-9", "import-3"}, 10},
		{"foreign ids ignored", []library.RootID{"dl-qbit-1", "import-2", "import-x"}, 3},
	}
	for _, c := range cases {
		if got := roots.NextImportN(c.ids...); got != c.want {
			t.Errorf("%s: NextImportN = %d; want %d", c.name, got, c.want)
		}
	}
}

// The shapes here are the ones the M6 step wrote into every store R2 left (its
// package is deleted; the literals are what it wrote): a drift is a migrated
// row the live code cannot read.
func TestRootscanShapeIsWhatM6Wrote(t *testing.T) {
	if roots.PrefixRootScan != "rootscan:" {
		t.Errorf("prefix %q, M6 wrote rootscan:", roots.PrefixRootScan)
	}
	if roots.BooksLibraryRoot != "books-library" {
		t.Errorf("books-library root %q, M6 wrote books-library", roots.BooksLibraryRoot)
	}
	for n, want := range map[int]library.RootID{0: "import-0", 1: "import-1", 12: "import-12", 345: "import-345"} {
		if got := roots.RootIDFor(n); got != want {
			t.Errorf("RootIDFor(%d) = %q, M6 wrote %q", n, got, want)
		}
	}
	for id, want := range map[library.RootID]struct {
		n  int
		ok bool
	}{"import-5": {5, true}, "import-05": {}, "books-library": {}, "import-": {}} {
		gn, gok := roots.ImportPathID(id)
		if gn != want.n || gok != want.ok {
			t.Errorf("ImportPathID(%q) = %d,%v; M6 read %d,%v", id, gn, gok, want.n, want.ok)
		}
	}
	at := time.Date(2026, 11, 20, 3, 4, 5, 0, time.UTC)
	last := at.Add(time.Hour)
	live := roots.ScanState{Enabled: true, CreatedAt: at, LastScan: &last, BookCount: 12}
	a, err := json.Marshal(live)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"enabled":true,"created_at":"2026-11-20T03:04:05Z","last_scan":"2026-11-20T04:04:05Z","book_count":12}`; string(a) != want {
		t.Errorf("row bytes:\n live %s\n M6   %s", a, want)
	}
	// And the no-LastScan form (omitempty).
	live.LastScan = nil
	a, _ = json.Marshal(live)
	if want := `{"enabled":true,"created_at":"2026-11-20T03:04:05Z","book_count":12}`; string(a) != want {
		t.Errorf("row bytes without LastScan:\n live %s\n M6   %s", a, want)
	}
}
