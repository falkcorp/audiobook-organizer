// file: internal/config/protected_paths_boundary_test.go
// guid: 9b3f2a61-d4c8-47e0-a519-6e2d8c0b7f34

package config

import (
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// pathCoveredByProtected must match on a separator boundary: a protected
// "/lib" does not cover the sibling "/lib2/...". Windows-style entries behave
// the same after the backslash normalisation.
func TestPathCoveredByProtected_SeparatorBoundary(t *testing.T) {
	cases := []struct {
		name      string
		path      string
		protected []string
		want      bool
	}{
		{"root itself", "/lib", []string{"/lib"}, true},
		{"under root", "/lib/x/a.itl", []string{"/lib"}, true},
		{"trailing sep root", "/lib/x", []string{"/lib/"}, true},
		{"sibling", "/lib2/x/a.itl", []string{"/lib"}, false},
		{"sibling, second entry matches", "/lib2/x", []string{"/lib", "/lib2"}, true},
		{"windows under", `C:\lib\x\a.itl`, []string{`C:\lib`}, true},
		{"windows sibling", `C:\lib2\x\a.itl`, []string{`C:\lib`}, false},
		{"empty entry ignored", "/lib2/x", []string{""}, false},
		{"empty path", "", []string{"/lib"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pathCoveredByProtected(tc.path, tc.protected); got != tc.want {
				t.Fatalf("pathCoveredByProtected(%q, %q) = %v, want %v", tc.path, tc.protected, got, tc.want)
			}
		})
	}
}

// A retired iTunes path outside core.library.protected_paths is a warning,
// never a config problem: a leftover key must not stop startup.
func TestITunesGuardPathWarnings(t *testing.T) {
	c := factoryDefaultConfigForTest()
	c.ITunes = GuardPaths{LibraryReadPath: "/archive/library.xml", MediaRoot: "/music2"}
	t.Cleanup(libroot.InstallProtectedPaths(nil))
	if got := c.ITunesGuardPathWarnings(); len(got) != 0 {
		t.Fatalf("before installation: %v", got)
	}
	libroot.SetProtectedPathsForTest(t, "/music", "/archive/library.xml")
	if got := c.Problems(); len(got) != 0 {
		t.Fatalf("an uncovered retired iTunes path must not be a config problem: %v", got)
	}
	got := strings.Join(c.ITunesGuardPathWarnings(), "\n")
	for _, key := range []string{"itunes.media_root", "itunes.library_read_path"} {
		if !strings.Contains(got, key) {
			t.Errorf("missing %s coverage warning: %s", key, got)
		}
	}
	libroot.SetProtectedPathsForTest(t, "/music2", "/archive")
	if got := c.ITunesGuardPathWarnings(); len(got) != 0 {
		t.Fatalf("covered: %v", got)
	}
}
