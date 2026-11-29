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
