// file: internal/fileops/validate_user_path_clean_test.go
// version: 1.0.0
// guid: 5e69e9d4-03ca-4975-86dc-84c87a0dd5f4
// last-edited: 2026-12-02

package fileops

import (
	"errors"
	"path/filepath"
	"testing"
)

// ValidateUserPath cleans its absolute path as a rooted path before anything
// reads the filesystem (the form go/path-injection recognises). That clean is
// the identity for the paths Abs returns, so the verdicts and the returned path
// must be exactly what they were: these tests pin the three shapes of request
// path a clean could plausibly change.

func TestValidateUserPath_TraversalOutOfTheRootIsRefused(t *testing.T) {
	l := newLayout(t)
	mustWrite(t, filepath.Join(l.outside, "Joker Origin.mp3"))

	for _, p := range []string{
		l.lib + "/../Arkham Vault/Joker Origin.mp3",
		l.lib + "/Batman Year One/../../Arkham Vault",
		filepath.Join(l.lib, "..", "Arkham Vault"),
		l.lib + "/../../../../../../etc/passwd",
		"/../../.." + l.outside,
	} {
		got, err := ValidateUserPath(importPathStore(l.lib), p)
		if !errors.Is(err, ErrPathNotAllowed) || got != "" {
			t.Errorf("%s: got (%q, %v), want a refusal", p, got, err)
		}
	}
}

func TestValidateUserPath_RelativePathIsAnchoredAtTheWorkingDirectory(t *testing.T) {
	l := newLayout(t)
	book := mustWrite(t, filepath.Join(l.lib, "Batman Year One", "01.mp3"))
	mustWrite(t, filepath.Join(l.outside, "Joker Origin.mp3"))
	mustLink(t, l.outside, filepath.Join(l.lib, "Harvey Dent"))
	t.Chdir(l.lib)

	// Inside the root: allowed, and the result is the absolute cleaned path.
	got, err := ValidateUserPath(importPathStore(l.lib), "Batman Year One/./01.mp3")
	if err != nil {
		t.Fatalf("relative path inside the root refused: %v", err)
	}
	if got != book {
		t.Fatalf("got %q, want %q", got, book)
	}

	// A relative path that looks root-relative is anchored at the working
	// directory, so it names a place under the root, not under "/".
	if got, err := ValidateUserPath(importPathStore(l.lib), "etc/passwd"); err != nil || got != filepath.Join(l.lib, "etc", "passwd") {
		t.Errorf("etc/passwd: got (%q, %v), want it anchored under the root", got, err)
	}

	// A relative path is not re-rooted at "/": these would be refused or
	// misjudged if the clean turned "x" into "/x" before Abs had anchored it.
	for _, p := range []string{
		"../Arkham Vault/Joker Origin.mp3", // out of the root
		"Harvey Dent/Joker Origin.mp3",     // through a link that leaves it
	} {
		if got, err := ValidateUserPath(importPathStore(l.lib), p); !errors.Is(err, ErrPathNotAllowed) {
			t.Errorf("%s: got (%q, %v), want ErrPathNotAllowed", p, got, err)
		}
	}
}

func TestValidateUserPath_SymlinkEscapeStillRefusedAfterTheClean(t *testing.T) {
	l := newLayout(t)
	target := mustWrite(t, filepath.Join(l.outside, "Two-Face.mp3"))
	mustLink(t, l.outside, filepath.Join(l.lib, "Harvey Dent"))
	mustLink(t, target, filepath.Join(l.lib, "Direct.mp3"))

	for _, p := range []string{
		filepath.Join(l.lib, "Harvey Dent", "Two-Face.mp3"),
		l.lib + "/Harvey Dent/../../Arkham Vault/Two-Face.mp3", // leaves the root by a textual .. after a link
		filepath.Join(l.lib, "Direct.mp3"),
	} {
		if got, err := ValidateUserPath(importPathStore(l.lib), p); !errors.Is(err, ErrPathNotAllowed) || got != "" {
			t.Errorf("%s: got (%q, %v), want a refusal", p, got, err)
		}
	}
}

func TestValidateUserPath_AllowedPathResultIsTheCleanedAbsolutePath(t *testing.T) {
	l := newLayout(t)
	book := mustWrite(t, filepath.Join(l.lib, "Batman Year One", "01.mp3"))

	for _, p := range []string{
		book,
		l.lib + "//Batman Year One///01.mp3",
		l.lib + "/Batman Year One/./01.mp3",
		l.lib + "/Batman Year One/../Batman Year One/01.mp3",
	} {
		got, err := ValidateUserPath(importPathStore(l.lib), p)
		if err != nil {
			t.Errorf("%s: refused: %v", p, err)
			continue
		}
		if want, _ := filepath.Abs(p); got != want || got != book {
			t.Errorf("%s: got %q, want %q", p, got, book)
		}
	}
}
