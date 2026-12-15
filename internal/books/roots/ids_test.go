// file: internal/books/roots/ids_test.go
// guid: 664662dc-903f-46b9-9d44-a69850387c5a

package roots_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/library"

	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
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

// The root-scan family M6 wrote on every store past the upgrade floor, frozen:
// a drift is a migrated row the live code cannot read.
func TestRootscanShapePinnedToM6(t *testing.T) {
	if roots.PrefixRootScan != flipshape.PrefixRootScan {
		t.Errorf("prefix %q != the retired M6 claim's %q", roots.PrefixRootScan, flipshape.PrefixRootScan)
	}
	if roots.BooksLibraryRoot != "books-library" {
		t.Errorf("books-library root = %q, M6 wrote %q", roots.BooksLibraryRoot, "books-library")
	}
	if got := roots.RootIDFor(12); got != "import-12" {
		t.Errorf("RootIDFor(12) = %q, M6 wrote %q", got, "import-12")
	}
	at := time.Date(2026, 11, 20, 3, 4, 5, 0, time.UTC)
	last := at.Add(time.Hour)
	live := roots.ScanState{Enabled: true, CreatedAt: at, LastScan: &last, BookCount: 12}
	for _, c := range []struct {
		name string
		last *time.Time
		want string
	}{
		{"with LastScan", &last, `{"enabled":true,"created_at":"2026-11-20T03:04:05Z","last_scan":"2026-11-20T04:04:05Z","book_count":12}`},
		{"without LastScan", nil, `{"enabled":true,"created_at":"2026-11-20T03:04:05Z","book_count":12}`},
	} {
		live.LastScan = c.last
		got, err := json.Marshal(live)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != c.want {
			t.Errorf("%s: row bytes differ:\n live %s\n M6   %s", c.name, got, c.want)
		}
	}
}
