// file: internal/franchise/library_test.go
// version: 1.0.0
// guid: 2b8d6f40-91c3-4e57-a0d2-6e73c15f8a94
// last-edited: 2026-12-02

package franchise

import (
	"reflect"
	"strings"
	"testing"
)

// standIn is the injected list every test below uses instead of the production
// names: Batman storylines, so no real series name sits in a fixture.
func standIn(t *testing.T) Library {
	t.Helper()
	lib := Library{Franchise: "gotham-knights", Terms: []string{"Court of Owls", "Knightfall"}}
	t.Cleanup(ReplaceLibraries([]Library{lib}))
	return lib
}

// The production list is non-empty, names the Battlestar Galactica franchise,
// and every one of its terms holds a value, a title, a path and a tag. The
// strings are built from the list itself.
func TestDefaultLibraries(t *testing.T) {
	libs := DefaultLibraries()
	if len(libs) == 0 {
		t.Fatal("no default Library")
	}
	found := false
	for _, l := range libs {
		found = found || l.Franchise == BattlestarGalactica
		for _, term := range l.Terms {
			for _, in := range []string{term, "The " + strings.ToUpper(term) + " Chronicles", "/lib/" + term + "/Book 1/x.m4b", strings.ReplaceAll(term, " ", "_")} {
				h, ok := Match(in)
				if !ok || h.Franchise != l.Franchise {
					t.Errorf("Match(%q) = %+v, %v; want franchise %s", in, h, ok, l.Franchise)
				}
			}
			if h, ok := MatchTitle("A " + term + " Story"); !ok || h.Franchise != l.Franchise {
				t.Errorf("MatchTitle names no %s hit for term %q: %+v %v", l.Franchise, term, h, ok)
			}
		}
		if !IsHeldTag(FranchiseTagPrefix+l.Franchise) || !IsHeldTag(" FRANCHISE:"+strings.ToUpper(l.Franchise)+" ") {
			t.Errorf("franchise tag of %s does not hold", l.Franchise)
		}
	}
	if !found {
		t.Errorf("no default Library for %s", BattlestarGalactica)
	}
	// DefaultLibraries is a copy: editing it does not change the matcher.
	libs[0].Terms[0] = "Batman: Hush"
	if Matches("Batman: Hush") {
		t.Error("editing the DefaultLibraries copy changed the matcher")
	}
}

// ReplaceLibraries injects a list and restore puts the previous one back.
func TestReplaceLibrariesInjectsAndRestores(t *testing.T) {
	prod := DefaultLibraries()[0].Terms[0]
	if !Matches(prod) {
		t.Fatalf("production term %q does not match before the swap", prod)
	}
	restore := ReplaceLibraries([]Library{{Franchise: "gotham-knights", Terms: []string{"Court of Owls"}}})
	if Matches(prod) {
		t.Errorf("production term %q still matches after the swap", prod)
	}
	if !Matches("Court of Owls") {
		t.Error("stand-in term does not match after the swap")
	}
	restore()
	if !Matches(prod) || Matches("Court of Owls") {
		t.Error("restore did not bring the previous list back")
	}
}

// Whole-word, separator-tolerant matching; the false-positive shapes.
func TestLibraryTermBoundaries(t *testing.T) {
	standIn(t)
	cases := []struct {
		in   string
		want bool
	}{
		{"Court of Owls", true},
		{"The Court of Owls Saga", true},
		{"court-of-owls", true},
		{"Court_of_Owls", true},
		{"/lib/Court.of.Owls/01.mp3", true},
		{"Knightfall", true},
		{"Batman: Knightfall - Part 2", true},
		{"/lib/KNIGHTFALL/x.m4b", true},
		{"Knightfall's Aftermath", true},
		{"Knightfallen", false},
		{"Preknightfall", false},
		{"Court of Owlsfeather", false},
		{"The Court of Owl", false},
		{"Batman: Hush", false},
		{"Batman: The Long Halloween", false},
		{"", false},
		// A non-ASCII value skips the ASCII prefilter and still matches.
		{"Knïghtfall — Knightfall", true},
	}
	for _, c := range cases {
		if got := Matches(c.in); got != c.want {
			t.Errorf("Matches(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// A Library hit is a non-core hit: the Repairs title rule holds a title that
// names it, and Detect reports title as weak, series and path as strong.
func TestLibraryHitInTitleRuleAndDetect(t *testing.T) {
	lib := standIn(t)
	h, ok := MatchTitle("Batman: Knightfall")
	if !ok || h.Franchise != lib.Franchise || h.Term != libraryTerm {
		t.Fatalf("MatchTitle = %+v, %v", h, ok)
	}
	if _, ok := MatchTitle("Batman: Hush"); ok {
		t.Error("MatchTitle held an unrelated Batman title")
	}
	r := Detect(Evidence{Title: "Batman: Knightfall"})
	if !r.Held() || r.Strong() {
		t.Errorf("a title-only hit should hold but be weak: %+v", r)
	}
	for _, ev := range []Evidence{
		{Series: "Court of Owls"},
		{Path: "/lib/Court of Owls/x.m4b"},
		{Narrators: []string{"Knightfall"}},
	} {
		r := Detect(ev)
		if !r.Strong() {
			t.Errorf("Detect(%+v) is not strong: %+v", ev, r)
		}
		if f, _ := r.Classify(); f != lib.Franchise {
			t.Errorf("Classify(%+v) = %q, want %q", ev, f, lib.Franchise)
		}
	}
}

// Classify: a Library franchise must not tie with Doctor Who. With one
// signal each, Doctor Who wins on rank, deterministically.
func TestClassifyLibraryRanksAfterBuiltins(t *testing.T) {
	standIn(t)
	for i := 0; i < 20; i++ {
		r := Detect(Evidence{Series: "Court of Owls", Path: "/lib/Doctor Who/x.m4b"})
		if f, _ := r.Classify(); f != DoctorWho {
			t.Fatalf("Classify = %q, want %q", f, DoctorWho)
		}
	}
	// Two library signals outnumber one Doctor Who signal.
	r := Detect(Evidence{Series: "Court of Owls", Path: "/lib/Knightfall/x.m4b", Publisher: "Doctor Who"})
	if f, _ := r.Classify(); f != "gotham-knights" {
		t.Fatalf("Classify = %q, want gotham-knights", f)
	}
}

// A hand-applied or fixer-written tag of the Library's franchise holds a book.
func TestLibraryTagHolds(t *testing.T) {
	lib := standIn(t)
	tag := FranchiseTagPrefix + lib.Franchise
	if tag, ok := HeldByTags([]string{"range:war-master", tag}); !ok || tag != FranchiseTagPrefix+lib.Franchise {
		t.Errorf("HeldByTags = %q, %v", tag, ok)
	}
	if IsHeldTag(FranchiseTagPrefix + "discworld") {
		t.Error("another franchise's tag holds")
	}
	r := Detect(Evidence{Tags: []string{tag}})
	if !r.Held() {
		t.Error("a Library franchise tag is not a signal")
	}
}

// The prefiltered MatchAll equals the unfiltered oracle with a Library list
// loaded: wrong anchors would lose matches here.
func TestMatchAllMatchesOracleWithLibraries(t *testing.T) {
	standIn(t)
	for _, in := range []string{
		"Court of Owls", "court-of-owls", "COURT_OF_OWLS", "/lib/Knightfall/01.mp3",
		"Batman: Knightfall - Part 2 (Court of Owls)", "Knightfallen", "Batman: Hush", "",
		"Knightfall", "Knïghtfall", "Doctor Who and the Court of Owls",
	} {
		got, want := MatchAll(in), oracleMatchAll(in)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("MatchAll(%q) = %+v, oracle %+v", in, got, want)
		}
	}
	// A non-ASCII term cannot use the prefilter and still matches.
	t.Cleanup(ReplaceLibraries([]Library{{Franchise: "gotham-knights", Terms: []string{"Batmån Beyond"}}}))
	if !Matches("Batmån Beyond") {
		t.Error("a non-ASCII Library term does not match")
	}
}
