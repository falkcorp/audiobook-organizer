// file: internal/fileops/allow_list_gates_test.go
// version: 1.0.0
// guid: a34ebc63-899a-4ce6-9546-0e69c9d668c2
// last-edited: 2026-11-29

package fileops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Every gate in the package goes through checkAllowed, so a link under an
// allowed prefix that leaves the allow-list is refused by all of them, and
// IsAllowedPath and ValidateUserPath never disagree.

func TestIsAllowedPath_ResolvesLinks(t *testing.T) {
	l := newLayout(t)
	ips := []database.ImportPath{{Path: l.lib}}
	target := mustWrite(t, filepath.Join(l.outside, "Joker Origin.mp3"))
	inside := mustWrite(t, filepath.Join(l.lib, "Real", "01.mp3"))
	out := mustLink(t, target, filepath.Join(l.lib, "Batman Year One", "01.mp3"))
	outDir := mustLink(t, l.outside, filepath.Join(l.lib, "Harvey Dent"))
	inLink := mustLink(t, filepath.Join(l.lib, "Real"), filepath.Join(l.lib, "Alias"))

	for p, want := range map[string]bool{
		inside:                                  true,
		filepath.Join(inLink, "01.mp3"):         true,
		filepath.Join(l.lib, "Nobody", "x"):     true,
		out:                                     false,
		outDir:                                  false,
		filepath.Join(outDir, "Two-Face.mp3"):   false,
		filepath.Join(outDir, "New", "x.mp3"):   false,
		target:                                  false,
		filepath.Join(l.lib+" Annex", "01.mp3"): false,
	} {
		if got := IsAllowedPath(p, ips); got != want {
			t.Errorf("IsAllowedPath(%q) = %v, want %v", p, got, want)
		}
	}
}

// The drift guard: the two exported gates answer the same question.
func TestIsAllowedPath_AgreesWithValidateUserPath(t *testing.T) {
	l := newLayout(t)
	target := mustWrite(t, filepath.Join(l.outside, "Joker Origin.mp3"))
	mustWrite(t, filepath.Join(l.lib, "Real", "01.mp3"))
	paths := []string{
		filepath.Join(l.lib, "Real", "01.mp3"),
		filepath.Join(l.lib, "Missing", "01.mp3"),
		mustLink(t, target, filepath.Join(l.lib, "Escape.mp3")),
		mustLink(t, l.outside, filepath.Join(l.lib, "Exit")),
		filepath.Join(l.lib, "Exit", "x"),
		target,
	}
	st := importPathStore(l.lib)
	for _, p := range paths {
		_, err := ValidateUserPath(st, p)
		if allowed := IsAllowedPath(p, []database.ImportPath{{Path: l.lib}}); allowed != (err == nil) {
			t.Errorf("%q: IsAllowedPath=%v but ValidateUserPath err=%v", p, allowed, err)
		}
	}
}

func TestBrowseDirectory_RefusesLinkedDirOutsideTheAllowList(t *testing.T) {
	l := newLayout(t)
	mustWrite(t, filepath.Join(l.outside, "Two-Face.mp3"))
	mustLink(t, l.outside, filepath.Join(l.lib, "Harvey Dent"))
	mustWrite(t, filepath.Join(l.lib, "Real", "01.mp3"))
	mustLink(t, filepath.Join(l.lib, "Real"), filepath.Join(l.lib, "Alias"))
	fs := NewFilesystemService(importPathStore(l.lib))

	if _, err := fs.BrowseDirectory(context.Background(), filepath.Join(l.lib, "Harvey Dent")); !errors.Is(err, ErrPathNotAllowed) {
		t.Errorf("browse of a link out: got %v, want ErrPathNotAllowed", err)
	}
	res, err := fs.BrowseDirectory(context.Background(), filepath.Join(l.lib, "Alias"))
	if err != nil || res.Count != 1 {
		t.Errorf("browse of a link that stays inside: got (%v, %v)", res, err)
	}
}

func TestExclusion_RefusesLinkedDirOutsideTheAllowList(t *testing.T) {
	l := newLayout(t)
	link := mustLink(t, l.outside, filepath.Join(l.lib, "Harvey Dent"))
	fs := NewFilesystemService(importPathStore(l.lib))

	if err := fs.CreateExclusion(context.Background(), link); !errors.Is(err, ErrPathNotAllowed) {
		t.Errorf("CreateExclusion through a link out: got %v, want ErrPathNotAllowed", err)
	}
	if _, err := os.Lstat(filepath.Join(l.outside, ".jabexclude")); !os.IsNotExist(err) {
		t.Errorf("a marker was written outside the allow-list: %v", err)
	}
	mustWrite(t, filepath.Join(l.outside, ".jabexclude"))
	if err := fs.RemoveExclusion(context.Background(), link); !errors.Is(err, ErrPathNotAllowed) {
		t.Errorf("RemoveExclusion through a link out: got %v, want ErrPathNotAllowed", err)
	}
	if _, err := os.Lstat(filepath.Join(l.outside, ".jabexclude")); err != nil {
		t.Errorf("a marker outside the allow-list was removed: %v", err)
	}
}

// A marker file that is already a link out is not written through.
func TestCreateExclusion_RefusesMarkerThatIsALinkOut(t *testing.T) {
	l := newLayout(t)
	victim := mustWrite(t, filepath.Join(l.outside, "Arkham Records.txt"))
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := mustMkdir(t, filepath.Join(l.lib, "Batman Year One"))
	mustLink(t, victim, filepath.Join(dir, ".jabexclude"))
	fs := NewFilesystemService(importPathStore(l.lib))

	if err := fs.CreateExclusion(context.Background(), dir); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("got %v, want ErrPathNotAllowed", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("the file outside the allow-list was overwritten: %q", b)
	}
}

func TestExclusion_StillWorksInsideAndUnderASymlinkedRoot(t *testing.T) {
	isolateAllowList(t)
	base := t.TempDir()
	realLib := mustMkdir(t, filepath.Join(base, "Wayne Manor Library"))
	rootLink := mustLink(t, realLib, filepath.Join(base, "Library Link"))
	dir := mustMkdir(t, filepath.Join(realLib, "Alfred"))
	fs := NewFilesystemService(importPathStore(rootLink))

	via := filepath.Join(rootLink, "Alfred")
	if err := fs.CreateExclusion(context.Background(), via); err != nil {
		t.Fatalf("CreateExclusion under a symlinked root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".jabexclude")); err != nil {
		t.Fatal(err)
	}
	if err := fs.RemoveExclusion(context.Background(), via); err != nil {
		t.Fatalf("RemoveExclusion under a symlinked root: %v", err)
	}
}

// countResolves swaps in a resolver that records every path it is asked about,
// and, for the paths in hang, fails the test (a stand-in for a hung mount).
func countResolves(t *testing.T, hang ...string) *[]string {
	t.Helper()
	var calls []string
	orig := resolveExisting
	resolveExisting = func(p string) (string, error) {
		calls = append(calls, p)
		for _, h := range hang {
			if p == h {
				t.Errorf("the check touched %q, an entry that does not contain the path", p)
			}
		}
		return orig(p)
	}
	t.Cleanup(func() { resolveExisting = orig })
	return &calls
}

// An entry that does not contain the path is not resolved when the entry that
// does contain it matches: a hung import-path mount cannot stall the check of
// a path under another entry.
func TestCheckAllowed_ContainingEntryFirstAndOthersUntouched(t *testing.T) {
	l := newLayout(t)
	dead := filepath.Join(t.TempDir(), "Dead Mount")
	f := mustWrite(t, filepath.Join(l.lib, "Batman Year One", "01.mp3"))
	calls := countResolves(t, dead)

	if _, err := ValidateUserPath(importPathStore(dead, l.lib), f); err != nil {
		t.Fatalf("path under the containing entry refused: %v", err)
	}
	if !IsAllowedPath(f, []database.ImportPath{{Path: dead}, {Path: l.lib}}) {
		t.Fatal("IsAllowedPath refused a path under the containing entry")
	}
	for _, c := range *calls {
		if c == dead {
			t.Fatalf("resolved the non-containing entry %q; calls: %v", dead, *calls)
		}
	}
}

// The other entries are still consulted when the containing one does not
// match, so a link into another allowed place is accepted and a refusal has
// looked at every entry.
func TestCheckAllowed_FallsBackToOtherEntries(t *testing.T) {
	isolateAllowList(t)
	base := t.TempDir()
	lib := mustMkdir(t, filepath.Join(base, "Gotham Library"))
	other := mustMkdir(t, filepath.Join(base, "Wayne Manor Library"))
	mustWrite(t, filepath.Join(other, "Alfred", "01.mp3"))
	link := mustLink(t, filepath.Join(other, "Alfred"), filepath.Join(lib, "Alias"))
	st := importPathStore(lib, other)

	if _, err := ValidateUserPath(st, filepath.Join(link, "01.mp3")); err != nil {
		t.Fatalf("link into another allowed entry refused: %v", err)
	}

	// A refusal has resolved the entries that do not contain the path too.
	calls := countResolves(t)
	esc := mustLink(t, mustMkdir(t, filepath.Join(base, "Arkham Vault")), filepath.Join(lib, "Exit"))
	if _, err := ValidateUserPath(st, esc); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("escape: got %v, want ErrPathNotAllowed", err)
	}
	seen := false
	for _, c := range *calls {
		if c == other {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("a refusal never looked at the other entry %q; calls: %v", other, *calls)
	}
}

// An unresolvable entry that does not contain the path costs nothing when the
// containing entry matches, and still does not sink a refusal's others.
func TestCheckAllowed_UnresolvableNonContainingEntryIsNotTouchedOnAccept(t *testing.T) {
	l := newLayout(t)
	loopA, loopB := filepath.Join(l.outside, "Loop A"), filepath.Join(l.outside, "Loop B")
	mustLink(t, loopB, loopA)
	mustLink(t, loopA, loopB)
	f := mustWrite(t, filepath.Join(l.lib, "Batman Year One", "01.mp3"))
	calls := countResolves(t, loopA)
	if _, err := ValidateUserPath(importPathStore(loopA, l.lib), f); err != nil {
		t.Fatalf("refused: %v", err)
	}
	if len(*calls) == 0 {
		t.Fatal("the resolver hook was never used")
	}
}

// Rule for an entry that resolves somewhere other than where it is spelled: it
// is honoured at its resolved location (symlinked roots are a legitimate
// layout), except for the filesystem root, which would admit everything.
func TestCheckAllowed_EntryThatResolvesElsewhereIsAllowedAtItsTarget(t *testing.T) {
	isolateAllowList(t)
	elsewhere := mustMkdir(t, filepath.Join(t.TempDir(), "Batcave Archive"))
	entry := mustLink(t, elsewhere, filepath.Join(t.TempDir(), "Library"))
	f := mustWrite(t, filepath.Join(elsewhere, "Alfred", "01.mp3"))
	ips := []database.ImportPath{{Path: entry}}

	if !IsAllowedPath(filepath.Join(entry, "Alfred", "01.mp3"), ips) {
		t.Error("a path under an entry that links to another folder was refused")
	}
	// The target's own spelling is not lexically under the entry, so it stays
	// refused: the allow-list is what is configured, resolved.
	if IsAllowedPath(f, ips) {
		t.Error("the entry's target spelled directly was admitted, though only the link is configured")
	}
}

// An entry spelled "/" admits nothing. IsWithin(path, "/") is true for every
// absolute path, which is the shape that must never reach an accept.
func TestCheckAllowed_EntryOfFilesystemRootAdmitsNothing(t *testing.T) {
	l := newLayout(t)
	f := mustWrite(t, filepath.Join(l.outside, "Joker Origin.mp3"))
	lib := mustWrite(t, filepath.Join(l.lib, "Batman Year One", "01.mp3"))
	root := string(os.PathSeparator)

	if IsAllowedPath(f, []database.ImportPath{{Path: root}}) {
		t.Error("a path was admitted by an allow-list entry of the filesystem root")
	}
	if _, err := ValidateUserPath(importPathStore(root), f); err != ErrPathNotAllowed {
		t.Errorf("got %v, want the bare ErrPathNotAllowed", err)
	}
	// A real entry beside the root entry still works, and still only for itself.
	ips := []database.ImportPath{{Path: root}, {Path: l.lib}}
	if !IsAllowedPath(lib, ips) {
		t.Error("the library entry beside a root entry stopped working")
	}
	if IsAllowedPath(f, ips) {
		t.Error("a root entry beside the library entry admitted a path outside the library")
	}
}

// An entry that is a link to "/" resolves to the root and admits nothing, and
// one that is replaced by such a link after being a folder stops admitting at
// once (entries are never cached).
func TestCheckAllowed_EntryLinkedToFilesystemRootAdmitsNothing(t *testing.T) {
	l := newLayout(t)
	f := mustWrite(t, filepath.Join(l.outside, "Joker Origin.mp3"))
	entry := filepath.Join(t.TempDir(), "Library")
	mustMkdir(t, entry)
	ips := []database.ImportPath{{Path: entry}}
	// Lexically under the entry, resolving (once the entry is a link to /)
	// to the file outside everything configured.
	through := filepath.Join(entry, f)

	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	mustLink(t, string(os.PathSeparator), entry)
	if IsAllowedPath(through, ips) {
		t.Fatalf("%s admitted through an entry that links to the filesystem root", through)
	}
	if _, err := ValidateUserPath(importPathStore(entry), through); err != ErrPathNotAllowed {
		t.Errorf("got %v, want the bare ErrPathNotAllowed", err)
	}

	// Replaced after use: a folder admits, then the same entry as a link does not.
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	mustMkdir(t, entry)
	inside := mustWrite(t, filepath.Join(entry, "Alfred", "01.mp3"))
	if !IsAllowedPath(inside, ips) {
		t.Fatal("an entry that is a plain folder refused its own file")
	}
	if err := os.RemoveAll(entry); err != nil {
		t.Fatal(err)
	}
	mustLink(t, string(os.PathSeparator), entry)
	if IsAllowedPath(filepath.Join(entry, f), ips) {
		t.Error("an entry replaced by a link to the filesystem root kept admitting")
	}
}

// An entry that cannot be resolved admits nothing through the resolved leg and
// is not rescued by matching the path as spelled: the entry may be a link out
// that cannot be followed. The seam stands in for an entry that errors while
// the path itself resolves.
func TestCheckAllowed_UnresolvableEntryAdmitsNothingEvenForAPathUnderIt(t *testing.T) {
	l := newLayout(t)
	f := mustWrite(t, filepath.Join(l.lib, "Batman Year One", "01.mp3"))
	ips := []database.ImportPath{{Path: l.lib}}
	if !IsAllowedPath(f, ips) {
		t.Fatal("control: the path was refused before the entry was made unresolvable")
	}

	orig := resolveExisting
	resolveExisting = func(p string) (string, error) {
		if p == filepath.Clean(l.lib) {
			return "", errors.New("permission denied")
		}
		return orig(p)
	}
	t.Cleanup(func() { resolveExisting = orig })

	if IsAllowedPath(f, ips) {
		t.Error("a path was admitted by lexical match under an entry that could not be resolved")
	}
	if _, err := ValidateUserPath(importPathStore(l.lib), f); err != ErrPathNotAllowed {
		t.Errorf("got %v, want the bare ErrPathNotAllowed", err)
	}
	// The other entries stay usable: a second, resolvable entry containing the
	// path admits it.
	if !IsAllowedPath(f, []database.ImportPath{{Path: l.lib}, {Path: filepath.Dir(l.lib)}}) {
		t.Error("an unresolvable entry sank a resolvable one")
	}
}

// A dangling link whose target has a ".." after a link is judged where the
// kernel would land, not where the target collapses as text. Both spellings
// would otherwise pass the gates and let a write go outside the allow-list.
func TestCheckAllowed_DanglingLinkWithDotDotAfterALinkIsRefused(t *testing.T) {
	l := newLayout(t)
	deep := mustMkdir(t, filepath.Join(l.outside, "deep"))
	sub := mustLink(t, deep, filepath.Join(l.lib, "sub"))
	absT := mustLink(t, sub+"/../planted.txt", filepath.Join(l.lib, "d"))
	relT := mustLink(t, "sub/../planted2.txt", filepath.Join(l.lib, "d2"))
	ips := []database.ImportPath{{Path: l.lib}}

	for name, p := range map[string]string{"absolute target": absT, "relative target": relT} {
		if IsAllowedPath(p, ips) {
			t.Errorf("%s: admitted, though a write through it lands outside the allow-list", name)
		}
		if _, err := ValidateUserPath(importPathStore(l.lib), p); err != ErrPathNotAllowed {
			t.Errorf("%s: got %v, want the bare ErrPathNotAllowed", name, err)
		}
	}
	// Control: a dangling link out with no ".." is refused too, and one whose
	// ".." stays inside is admitted.
	if IsAllowedPath(mustLink(t, filepath.Join(l.outside, "nope"), filepath.Join(l.lib, "d3")), ips) {
		t.Error("a plain dangling link out was admitted")
	}
	inner := mustMkdir(t, filepath.Join(l.lib, "Real", "deeper"))
	innerLink := mustLink(t, inner, filepath.Join(l.lib, "inner"))
	if !IsAllowedPath(mustLink(t, innerLink+"/../gone.txt", filepath.Join(l.lib, "d4")), ips) {
		t.Error("a dangling link whose .. stays inside the allow-list was refused")
	}
}

// CreateExclusion does not write a marker through a planted dangling
// .jabexclude link of that shape.
func TestCreateExclusion_RefusesMarkerThatIsADanglingLinkWithDotDot(t *testing.T) {
	l := newLayout(t)
	deep := mustMkdir(t, filepath.Join(l.outside, "deep"))
	mustLink(t, deep, filepath.Join(l.lib, "sub"))
	book := mustMkdir(t, filepath.Join(l.lib, "Batman Year One"))
	mustLink(t, l.lib+"/sub/../marker-landed", filepath.Join(book, ".jabexclude"))

	err := NewFilesystemService(importPathStore(l.lib)).CreateExclusion(context.Background(), book)
	if err == nil {
		t.Error("CreateExclusion succeeded through a marker that leaves the allow-list")
	}
	if _, serr := os.Stat(filepath.Join(l.outside, "marker-landed")); serr == nil {
		t.Error("a marker was written outside the allow-list")
	}
}

// A faulty allow-list entry is reported once per interval, not once per call:
// checkAllowed runs per file in whole-library loops.
func TestWarnEntryFault_IsThrottledPerEntry(t *testing.T) {
	entry := filepath.Join(t.TempDir(), "Dead Mount")
	warnEntryFault(entry, "allow-list entry %s cannot be resolved", entry)
	first, ok := entryFaultLogged.Load(entry)
	if !ok {
		t.Fatal("the first report was not recorded")
	}
	warnEntryFault(entry, "allow-list entry %s cannot be resolved", entry)
	again, _ := entryFaultLogged.Load(entry)
	if !again.(time.Time).Equal(first.(time.Time)) {
		t.Error("a second report inside the interval was not suppressed")
	}

	old := entryFaultLogInterval
	entryFaultLogInterval = 0
	t.Cleanup(func() { entryFaultLogInterval = old })
	warnEntryFault(entry, "allow-list entry %s cannot be resolved", entry)
	later, _ := entryFaultLogged.Load(entry)
	if !later.(time.Time).After(first.(time.Time)) {
		t.Error("the entry was not reported again once the interval had passed")
	}
}
