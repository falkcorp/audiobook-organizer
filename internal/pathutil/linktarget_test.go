// file: internal/pathutil/linktarget_test.go
// version: 1.0.0
// guid: c8d2e5a1-3f64-4b79-9e0a-5d7b1c4f8a23
// last-edited: 2026-11-29

package pathutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// realResolve is the lookup a caller supplies: the kernel's answer for p.
func realResolve(p string) (string, bool, error) {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false, nil
	}
	return r, true, nil
}

func TestApplyLinkTarget(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	vault := filepath.Join(base, "Arkham Vault")
	deep := filepath.Join(vault, "deep")
	home := filepath.Join(base, "Gotham")
	for _, d := range []string{deep, home, filepath.Join(home, "plain")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(vault, "hush.m4b")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(deep, filepath.Join(home, "sub")); err != nil {
		t.Fatal(err)
	}
	// Names whose last byte is a separator: U+4E2F (and U+012F) are 0x2F
	// truncated. The folder is a link, so the ".." after it applies to the
	// link's target; cut at the rune's low byte, the name splits in two and
	// the ".." lands after the wrong component.
	if err := os.Symlink(deep, filepath.Join(home, "Joker\u4e2f")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(deep, filepath.Join(home, "Harley\u012f")); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, target, want string
		unplaceable        bool
	}{
		{"dotdot after a linked folder", "sub/../hush.m4b", filepath.Join(vault, "hush.m4b"), false},
		{"absolute, dotdot after a linked folder", filepath.Join(home, "sub") + "/../hush.m4b", filepath.Join(vault, "hush.m4b"), false},
		{"dotdot after a plain folder", "plain/../hush.m4b", filepath.Join(home, "hush.m4b"), false},
		{"leading dotdot", "../Arkham Vault/hush.m4b", filepath.Join(vault, "hush.m4b"), false},
		{"no dotdot", "plain/x.m4b", filepath.Join(home, "plain", "x.m4b"), false},
		{"dotdot after a linked folder named with U+4E2F", "Joker\u4e2f/../hush.m4b", filepath.Join(vault, "hush.m4b"), false},
		{"dotdot after a linked folder named with U+012F", "Harley\u012f/../hush.m4b", filepath.Join(vault, "hush.m4b"), false},
		{"dotdot after a missing folder", "nope/../hush.m4b", "", true},
		{"dotdot after a file", "../Arkham Vault/hush.m4b/../x", "", true},
		{"dotdot after a missing then more", "nope/a/../b", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ApplyLinkTarget(home, tc.target, realResolve)
			if tc.unplaceable {
				if !errors.Is(err, ErrLinkTargetUnplaceable) {
					t.Fatalf("got %q, %v, want ErrLinkTargetUnplaceable", got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v, want %q", got, err, tc.want)
			}
		})
	}

	boom := errors.New("permission denied")
	if _, err := ApplyLinkTarget(home, "sub/../x", func(string) (string, bool, error) { return "", false, boom }); !errors.Is(err, boom) {
		t.Fatalf("a resolver doubt must come back unchanged, got %v", err)
	}
}

func TestHasDotDot(t *testing.T) {
	for in, want := range map[string]bool{"a/../b": true, "..": true, "a/b": false, "a..b": false, "a/.../b": false, "a/\u012f../b": false, "a/x\u4e2f../b": false, "x\u4e2f/../b": true} {
		if HasDotDot(in) != want {
			t.Errorf("HasDotDot(%q) = %v, want %v", in, !want, want)
		}
	}
}
