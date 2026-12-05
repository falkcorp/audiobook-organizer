// file: internal/nameident/nameident_test.go
// version: 1.0.0
// guid: 8e2d4f71-3a6c-4b59-b0d7-6c1a9e5f2b38
// last-edited: 2026-11-30

package nameident

import (
	"slices"
	"testing"
)

// The identifiers below are synthetic: check digits computed for made-up
// bodies (9780000000019, ISBN-10 1930000022 = 9781930000025), and ASINs that
// spell nothing real.

func TestASINs(t *testing.T) {
	cases := []struct {
		name string
		want []string
	}{
		{"Batman Year One [B0GOTHAM99]", []string{"B0GOTHAM99"}},
		{"Hush_B01ARKHAM1_part1", []string{"B01ARKHAM1"}},
		{"B0BATCAVE1 - The Long Halloween", []string{"B0BATCAVE1"}},
		{"The Killing Joke.B0JOKER123", []string{"B0JOKER123"}},
		// A lower-case b0 token is a word as written, not an ASIN.
		{"Knightfall b0gotham99", nil},
		// No digit after B: an English word in capitals.
		{"BATMOBILES of Gotham", nil},
		// A bare ten-digit run is not an ASIN (a date, a catalog number).
		{"Dark Victory 1930000022", nil},
		// Inside a longer token (a hash) it is not one either.
		{"Batman xB0GOTHAM99y", nil},
		{"Batman B0GOTHAM999", nil},
		// Two of one: both reported (Extract decides on conflicts).
		{"B0GOTHAM99 B0ARKHAM11 B0GOTHAM99", []string{"B0GOTHAM99", "B0ARKHAM11"}},
	}
	for _, c := range cases {
		if got := ASINs(c.name); !slices.Equal(got, c.want) {
			t.Errorf("ASINs(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestISBNs(t *testing.T) {
	cases := []struct {
		name string
		want []string
	}{
		{"Batman Year One 9780000000019", []string{"9780000000019"}},
		{"Hush_978-0-00-000001-9_disc1", []string{"9780000000019"}},
		{"Batman 979-1-00-000002-2", []string{"9791000000022"}},
		// Labelled ISBN-10, several spellings, converted to ISBN-13.
		{"The Long Halloween ISBN 1930000022", []string{"9781930000025"}},
		{"The Long Halloween isbn_1930000022", []string{"9781930000025"}},
		{"The Long Halloween (ISBN-10 1-930000-02-2)", []string{"9781930000025"}},
		// Hyphenated four-group ISBN-10, no label.
		{"Dark Victory 1-930000-02-2", []string{"9781930000025"}},
		// Bad checksum: refused (13 and 10).
		{"Batman Year One 9780000000018", nil},
		{"The Long Halloween ISBN 1930000023", nil},
		// A bare ten-digit run, even with a right ISBN-10 check: no label,
		// no hyphens, so a catalog number is not read as an ISBN.
		{"Dark Victory 1930000022", nil},
		{"Batman Catalog DC-0000000019", nil},
		// Years and short numbers.
		{"Batman Year One (1986)", nil},
		{"Batman 1939-2039 Anniversary", nil},
		// 978-prefixed run inside a longer digit run or a hash.
		{"Hush 197800000000190", nil},
		{"Hush a9780000000019b", nil},
		// 13 digits without the 978/979 prefix.
		{"Hush 1230000000019", nil},
		// The ISBN-13's hyphenated tail is not read as an ISBN-10 too.
		{"Hush 978-1-930000-01-8", []string{"9781930000018"}},
	}
	for _, c := range cases {
		if got := ISBNs(c.name); !slices.Equal(got, c.want) {
			t.Errorf("ISBNs(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestExtract(t *testing.T) {
	t.Run("file name", func(t *testing.T) {
		f := Extract("/lib/Bruce Wayne/Batman Year One/Batman Year One [B0GOTHAM99].m4b")
		if f.ASIN != "B0GOTHAM99" || f.ASINSource != SourceFileName || f.ISBN13 != "" {
			t.Fatalf("got %+v", f)
		}
	})
	t.Run("folder name", func(t *testing.T) {
		f := Extract("/lib/Bruce Wayne/Hush [9780000000019]/01 Hush.mp3", "/lib/Bruce Wayne/Hush [9780000000019]/02 Hush.mp3")
		if f.ISBN13 != "9780000000019" || f.ISBNSource != SourceFolderName || f.ASIN != "" {
			t.Fatalf("got %+v", f)
		}
	})
	t.Run("multi-file book path is the folder", func(t *testing.T) {
		f := Extract("/lib/Selina Kyle/Batman Vol. 1 B0BATCAVE1")
		if f.ASIN != "B0BATCAVE1" || f.ASINSource != SourceFolderName {
			t.Fatalf("got %+v", f)
		}
	})
	t.Run("ancestor folders are not read", func(t *testing.T) {
		f := Extract("/lib/B0GOTHAM99/Hush/Hush.m4b")
		if !f.Empty() {
			t.Fatalf("got %+v, want nothing", f)
		}
	})
	t.Run("conflicting ASINs name none", func(t *testing.T) {
		f := Extract("/lib/Hush/Hush B0GOTHAM99.m4b", "/lib/Hush/Hush B0ARKHAM11.m4b")
		if f.ASIN != "" || f.ASINSource != "" {
			t.Fatalf("got %+v, want no ASIN on a conflict", f)
		}
	})
	t.Run("conflicting ISBNs name none but keep the ASIN", func(t *testing.T) {
		f := Extract("/lib/Hush B0GOTHAM99/Hush 9780000000019.m4b", "/lib/Hush B0GOTHAM99/Hush 9791000000022.m4b")
		if f.ISBN13 != "" || f.ASIN != "B0GOTHAM99" {
			t.Fatalf("got %+v", f)
		}
	})
	t.Run("agreeing values: file source wins", func(t *testing.T) {
		f := Extract("/lib/Hush B0GOTHAM99/Hush B0GOTHAM99.m4b")
		if f.ASIN != "B0GOTHAM99" || f.ASINSource != SourceFileName {
			t.Fatalf("got %+v", f)
		}
	})
	t.Run("nothing", func(t *testing.T) {
		if f := Extract("/lib/Bruce Wayne/Batman Year One (1986)/Batman Year One.m4b", ""); !f.Empty() {
			t.Fatalf("got %+v", f)
		}
	})
}
