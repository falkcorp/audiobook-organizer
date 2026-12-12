// file: internal/fileops/validate_user_path_test.go
// guid: 6891d810-38de-4b8b-80f5-f3d4e6ff3d05

package fileops

import (
	"errors"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// isolateAllowList empties the default prefixes and RootDir for the test, so
// the allow-list is exactly the import paths the test registers. Without it a
// TMPDIR under /home or /data would make every "outside" folder allowed.
func isolateAllowList(t *testing.T) {
	t.Helper()
	oldDefaults := defaultBrowseAllowPrefixes
	oldRoot := libroot.Dir()
	defaultBrowseAllowPrefixes = nil
	setRootDir(t, "")
	t.Cleanup(func() {
		defaultBrowseAllowPrefixes = oldDefaults
		config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(oldRoot) })
	})
}

func setRootDir(t *testing.T, dir string) {
	t.Helper()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(dir) })
}

func importPathStore(roots ...string) *mocks.MockImportPathStore {
	ips := make([]database.ImportPath, 0, len(roots))
	for _, r := range roots {
		ips = append(ips, database.ImportPath{Path: r})
	}
	st := new(mocks.MockImportPathStore)
	st.On("GetAllImportPaths").Return(ips, nil)
	return st
}

func mustMkdir(t *testing.T, p string) string {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustWrite(t *testing.T, p string) string {
	t.Helper()
	mustMkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, []byte("not really audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustLink(t *testing.T, target, link string) string {
	t.Helper()
	mustMkdir(t, filepath.Dir(link))
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	return link
}

// layout is a library folder (the only allowed root) beside a folder that is
// not allowed.
type layout struct{ lib, outside string }

func newLayout(t *testing.T) layout {
	t.Helper()
	isolateAllowList(t)
	base := t.TempDir()
	return layout{
		lib:     mustMkdir(t, filepath.Join(base, "Gotham Library")),
		outside: mustMkdir(t, filepath.Join(base, "Arkham Vault")),
	}
}

func TestValidateUserPath_PlainFileUnderRootIsAllowed(t *testing.T) {
	l := newLayout(t)
	f := mustWrite(t, filepath.Join(l.lib, "Batman Year One", "01.mp3"))
	got, err := ValidateUserPath(importPathStore(l.lib), f)
	if err != nil {
		t.Fatalf("plain file under the root refused: %v", err)
	}
	if got != f {
		t.Fatalf("got %q, want the path as given %q", got, f)
	}
}

func TestValidateUserPath_RefusesLinkedFileEscapingTheAllowList(t *testing.T) {
	l := newLayout(t)
	target := mustWrite(t, filepath.Join(l.outside, "Joker Origin.mp3"))
	link := mustLink(t, target, filepath.Join(l.lib, "Batman Year One", "01.mp3"))

	got, err := ValidateUserPath(importPathStore(l.lib), link)
	if !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("link to a file outside the allow-list: got (%q, %v), want ErrPathNotAllowed", got, err)
	}
	if got != "" {
		t.Fatalf("a refusal must return no path, got %q", got)
	}
}

func TestValidateUserPath_RefusesLinkedDirEscapingTheAllowList(t *testing.T) {
	l := newLayout(t)
	mustWrite(t, filepath.Join(l.outside, "Two-Face.mp3"))
	mustLink(t, l.outside, filepath.Join(l.lib, "Harvey Dent"))

	for _, p := range []string{
		filepath.Join(l.lib, "Harvey Dent"),                  // the link itself
		filepath.Join(l.lib, "Harvey Dent", "Two-Face.mp3"),  // a file through it
		filepath.Join(l.lib, "Harvey Dent", "New Book", "x"), // not there yet, below the link
	} {
		if _, err := ValidateUserPath(importPathStore(l.lib), p); !errors.Is(err, ErrPathNotAllowed) {
			t.Errorf("%s: got %v, want ErrPathNotAllowed", p, err)
		}
	}
}

func TestValidateUserPath_RefusesDanglingLinkOutsideTheAllowList(t *testing.T) {
	l := newLayout(t)
	mustLink(t, filepath.Join(l.outside, "Not Yet Written.mp3"), filepath.Join(l.lib, "Scarecrow.mp3"))
	if _, err := ValidateUserPath(importPathStore(l.lib), filepath.Join(l.lib, "Scarecrow.mp3")); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("dangling link out of the allow-list: got %v, want ErrPathNotAllowed", err)
	}
}

func TestValidateUserPath_RefusesLinkLoop(t *testing.T) {
	l := newLayout(t)
	a, b := filepath.Join(l.lib, "Riddle A"), filepath.Join(l.lib, "Riddle B")
	mustLink(t, b, a)
	mustLink(t, a, b)
	_, err := ValidateUserPath(importPathStore(l.lib), filepath.Join(a, "01.mp3"))
	if err != ErrPathNotAllowed {
		t.Fatalf("link loop: got %v, want exactly ErrPathNotAllowed", err)
	}
}

func TestValidateUserPath_AllowsLinkThatStaysInside(t *testing.T) {
	l := newLayout(t)
	real := mustWrite(t, filepath.Join(l.lib, "Real", "01.mp3"))
	alias := mustLink(t, filepath.Join(l.lib, "Real"), filepath.Join(l.lib, "Alias"))
	fileLink := mustLink(t, real, filepath.Join(l.lib, "Shortcut.mp3"))

	for _, p := range []string{
		alias,
		filepath.Join(alias, "01.mp3"),
		fileLink,
		filepath.Join(alias, "New Book", "01.mp3"), // not there yet, below an inside link
	} {
		got, err := ValidateUserPath(importPathStore(l.lib), p)
		if err != nil {
			t.Errorf("%s: link that stays inside refused: %v", p, err)
			continue
		}
		// The caller gets the spelling it passed (stored FilePath values and
		// path-keyed row lookups use that), not where the link points.
		if got != p {
			t.Errorf("returned %q, want the lexical path %q", got, p)
		}
	}
}

func TestValidateUserPath_ReturnsCleanedLexicalPathNotTheResolvedOne(t *testing.T) {
	l := newLayout(t)
	real := mustWrite(t, filepath.Join(l.lib, "Real", "01.mp3"))
	mustLink(t, filepath.Join(l.lib, "Real"), filepath.Join(l.lib, "Alias"))

	messy := filepath.Join(l.lib, "Alias", ".", "..", "Alias", "01.mp3")
	got, err := ValidateUserPath(importPathStore(l.lib), messy)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(l.lib, "Alias", "01.mp3"); got != want {
		t.Fatalf("got %q, want %q (cleaned, link kept)", got, want)
	}
	if got == real {
		t.Fatalf("returned the resolved path %q", got)
	}
}

func TestValidateUserPath_SymlinkedAllowedRootStillWorks(t *testing.T) {
	isolateAllowList(t)
	base := t.TempDir()
	realLib := mustMkdir(t, filepath.Join(base, "Wayne Manor Library"))
	rootLink := mustLink(t, realLib, filepath.Join(base, "Library Link"))
	mustWrite(t, filepath.Join(realLib, "Alfred", "01.mp3"))

	for _, p := range []string{
		filepath.Join(rootLink, "Alfred", "01.mp3"),
		filepath.Join(rootLink, "Alfred", "not yet", "01.mp3"),
	} {
		got, err := ValidateUserPath(importPathStore(rootLink), p)
		if err != nil {
			t.Errorf("%s under a symlinked import root refused: %v", p, err)
		} else if got != p {
			t.Errorf("returned %q, want %q", got, p)
		}
	}

	// And as RootDir, which has the same shape.
	setRootDir(t, rootLink)
	if _, err := ValidateUserPath(importPathStore(), filepath.Join(rootLink, "Alfred", "01.mp3")); err != nil {
		t.Errorf("symlinked RootDir refused: %v", err)
	}
}

func TestValidateUserPath_LinkOutOfASymlinkedRootIsStillRefused(t *testing.T) {
	isolateAllowList(t)
	base := t.TempDir()
	realLib := mustMkdir(t, filepath.Join(base, "Wayne Manor Library"))
	rootLink := mustLink(t, realLib, filepath.Join(base, "Library Link"))
	outside := mustWrite(t, filepath.Join(base, "Arkham Vault", "Joker Origin.mp3"))
	mustLink(t, outside, filepath.Join(realLib, "Alfred", "01.mp3"))

	if _, err := ValidateUserPath(importPathStore(rootLink), filepath.Join(rootLink, "Alfred", "01.mp3")); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("escape through a symlinked root: got %v, want ErrPathNotAllowed", err)
	}
}

func TestValidateUserPath_NonexistentPathUnderLinkedAncestor(t *testing.T) {
	l := newLayout(t)
	// Not there at all, no links: allowed (the caller's stat reports it).
	if _, err := ValidateUserPath(importPathStore(l.lib), filepath.Join(l.lib, "Nobody", "01.mp3")); err != nil {
		t.Errorf("path that does not exist under the root refused: %v", err)
	}
	// A component that is a file, not a folder.
	f := mustWrite(t, filepath.Join(l.lib, "Plain File.mp3"))
	if _, err := ValidateUserPath(importPathStore(l.lib), filepath.Join(f, "01.mp3")); err != nil {
		t.Errorf("path below a plain file refused: %v", err)
	}
	// Not there, below a link that leaves: refused.
	mustLink(t, l.outside, filepath.Join(l.lib, "Exit"))
	if _, err := ValidateUserPath(importPathStore(l.lib), filepath.Join(l.lib, "Exit", "Nobody", "01.mp3")); !errors.Is(err, ErrPathNotAllowed) {
		t.Errorf("missing path below an escaping link: got %v, want ErrPathNotAllowed", err)
	}
}

// TestValidateUserPath_TempDirSpelling covers darwin, where t.TempDir() is
// /var/folders/..., a spelling that resolves to /private/var/...: the lexical
// path and the registered root are both in the spelling the OS handed out, and
// only the resolved comparison has to see them as the same place.
func TestValidateUserPath_TempDirSpelling(t *testing.T) {
	isolateAllowList(t)
	root := t.TempDir()
	f := mustWrite(t, filepath.Join(root, "Batman Year One", "01.mp3"))
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" && resolvedRoot == root {
		t.Logf("note: t.TempDir() %q did not resolve to a different spelling on this darwin host", root)
	}
	if _, err := ValidateUserPath(importPathStore(root), f); err != nil {
		t.Fatalf("file under the TempDir spelling %q (resolves to %q) refused: %v", root, resolvedRoot, err)
	}
}

// TestValidateUserPath_UnresolvableEntryDoesNotSinkTheOthers: an allow-list
// entry that is a link loop allows nothing, but a good entry still does, and
// the refusal is still just the sentinel.
func TestValidateUserPath_UnresolvableEntryDoesNotSinkTheOthers(t *testing.T) {
	l := newLayout(t)
	loopA, loopB := filepath.Join(l.outside, "Loop A"), filepath.Join(l.outside, "Loop B")
	mustLink(t, loopB, loopA)
	mustLink(t, loopA, loopB)
	f := mustWrite(t, filepath.Join(l.lib, "Batman Year One", "01.mp3"))

	if _, err := ValidateUserPath(importPathStore(loopA, l.lib), f); err != nil {
		t.Errorf("a good entry beside a looping one refused: %v", err)
	}
	// A path that escapes the good entry is refused, and the refusal names
	// the entry that could not be resolved, the useful lead for an operator.
	esc := mustLink(t, l.outside, filepath.Join(l.lib, "Exit"))
	_, err := ValidateUserPath(importPathStore(loopA, l.lib), esc)
	if !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("escape beside a looping entry: got %v, want ErrPathNotAllowed", err)
	}
	if err != ErrPathNotAllowed {
		t.Errorf("refusal %q must be the bare sentinel; the unresolvable entry goes to the log", err)
	}
}

// The refusal reaches clients (handlers pass err.Error() through), so it must
// say nothing about where a link points or how the allow-list is laid out. The
// detail is logged on the server instead.
func TestValidateUserPath_RefusalTextLeaksNoResolvedPathOrAllowListEntry(t *testing.T) {
	l := newLayout(t)
	target := mustWrite(t, filepath.Join(l.outside, "Joker Origin.mp3"))
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	loopA, loopB := filepath.Join(l.outside, "Loop A"), filepath.Join(l.outside, "Loop B")
	mustLink(t, loopB, loopA)
	mustLink(t, loopA, loopB)
	fileLink := mustLink(t, target, filepath.Join(l.lib, "Batman Year One", "01.mp3"))
	dirLink := mustLink(t, l.outside, filepath.Join(l.lib, "Harvey Dent"))
	loopLink := mustLink(t, loopA, filepath.Join(l.lib, "Riddler"))

	cases := map[string]struct {
		store *mocks.MockImportPathStore
		path  string
	}{
		"linked file out":    {importPathStore(l.lib), fileLink},
		"linked dir out":     {importPathStore(l.lib), filepath.Join(dirLink, "Two-Face.mp3")},
		"link loop":          {importPathStore(l.lib), filepath.Join(loopLink, "01.mp3")},
		"loop in allow-list": {importPathStore(loopA, l.lib), fileLink},
		"lexically outside":  {importPathStore(l.lib), target},
	}
	for name, c := range cases {
		_, err := ValidateUserPath(c.store, c.path)
		if err == nil {
			t.Errorf("%s: want a refusal", name)
			continue
		}
		msg := err.Error()
		if msg != ErrPathNotAllowed.Error() {
			t.Errorf("%s: client-facing message is %q, want exactly %q", name, msg, ErrPathNotAllowed.Error())
		}
		for _, leak := range []string{resolvedTarget, target, l.outside, "Arkham Vault", "Joker Origin", "Loop A", "Gotham Library"} {
			if strings.Contains(msg, leak) {
				t.Errorf("%s: message %q leaks %q", name, msg, leak)
			}
		}
	}
}

func TestValidateUserPath_StillRefusesLexicallyOutsidePaths(t *testing.T) {
	l := newLayout(t)
	f := mustWrite(t, filepath.Join(l.outside, "Joker Origin.mp3"))
	if _, err := ValidateUserPath(importPathStore(l.lib), f); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("plain file outside the allow-list: got %v, want ErrPathNotAllowed", err)
	}
	// A sibling that shares the root's name as a prefix is not inside it.
	sib := mustWrite(t, filepath.Join(l.lib+" Annex", "01.mp3"))
	if _, err := ValidateUserPath(importPathStore(l.lib), sib); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("sibling sharing a name prefix: got %v, want ErrPathNotAllowed", err)
	}
	if _, err := ValidateUserPath(importPathStore(l.lib), ""); err == nil || strings.Contains(err.Error(), "not in allowed") {
		t.Fatalf("empty path: got %v", err)
	}
}
