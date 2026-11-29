// file: internal/pathutil/protected_dotdot_test.go
// version: 1.0.0
// guid: 0c0e7d7a-4f55-4f0e-9f2f-6a6a1b9d5c31
// last-edited: 2026-11-29

package pathutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A dangling link's target is applied against where the folders before a ".."
// really are. "<link>/../x" lands beside what <link> points at, not beside the
// folder the link sits in, which is what collapsing it as text gives.
func TestResolveExistingPrefix_DotDotAfterALinkInADanglingTarget(t *testing.T) {
	f := newProtectedFixture(t)
	realItunes, err := filepath.EvalSymlinks(f.itunes)
	require.NoError(t, err)
	// deep -> <protected>/Hush; "deep/.." is the protected folder itself.
	deep := f.link(t, filepath.Dir(f.hush), "deep")
	want := filepath.Join(realItunes, "gone.m4b")

	absLink := filepath.Join(f.arkham, "dangling-abs-dotdot.m4b")
	require.NoError(t, os.Symlink(deep+"/../gone.m4b", absLink))
	relLink := filepath.Join(f.base, "lib", "dangling-rel-dotdot.m4b")
	require.NoError(t, os.Symlink("deep/../gone.m4b", relLink))

	for name, p := range map[string]string{"absolute target": absLink, "relative target": relLink} {
		t.Run(name, func(t *testing.T) {
			got, err := ResolveExistingPrefix(p)
			require.NoError(t, err)
			assert.Equal(t, want, got, "the lexical collapse would give the link's own folder")
			prot, err := UnderProtectedPath(p, []string{f.itunes})
			require.NoError(t, err)
			assert.True(t, prot, "a link whose target reaches the protected folder through a link and a .. is protected")
		})
	}
}

// A ".." at the start of a relative target is applied to the real folder the
// link lives in, even when that folder is reached through a link; a "." and a
// doubled separator are nothing.
func TestResolveExistingPrefix_LeadingDotDotAndNoiseInADanglingTarget(t *testing.T) {
	f := newProtectedFixture(t)
	realItunes, err := filepath.EvalSymlinks(f.itunes)
	require.NoError(t, err)
	alias := f.link(t, f.arkham, "alias") // alias -> Arkham
	l := filepath.Join(alias, "dangling.m4b")
	require.NoError(t, os.Symlink("../Gotham Music//./gone.m4b", l))

	got, err := ResolveExistingPrefix(l)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(realItunes, "gone.m4b"), got)
}

// A ".." after a component that is not an existing folder cannot be placed (the
// kernel refuses to open it), so it is an error rather than a guess.
func TestResolveExistingPrefix_DotDotAfterAMissingComponentFailsClosed(t *testing.T) {
	f := newProtectedFixture(t)
	l := filepath.Join(f.arkham, "dangling-missing.m4b")
	require.NoError(t, os.Symlink("not-there/../gone.m4b", l))
	_, err := ResolveExistingPrefix(l)
	assert.Error(t, err)
	_, err = UnderProtectedPath(l, []string{f.itunes})
	assert.Error(t, err, "a protected-path check must not read this as unprotected")
}

// A rune whose low byte is a path separator is part of a name. U+012F is 0x2F
// ("/") truncated to a byte; splitting on the truncated rune would cut the
// component where the kernel does not, and resolve a different path.
func TestResolveExistingPrefix_NonASCIINamesAreNotSplitOnTruncatedRunes(t *testing.T) {
	f := newProtectedFixture(t)
	realArkham, err := filepath.EvalSymlinks(f.arkham)
	require.NoError(t, err)
	deep := f.link(t, filepath.Dir(f.hush), "deep")

	for _, name := range []string{"a\u012fb", "a\u015cb", "caf\u00e9"} { // U+012F (low byte 0x2F), U+015C (low byte 0x5C), an accent; U+012E is left out, it case-folds onto U+012F on a case-insensitive volume
		t.Run(name, func(t *testing.T) {
			// "<name>/.." then a file: the name is one component, so ".." cancels it.
			l := filepath.Join(f.arkham, "dangling-"+name+".m4b")
			require.NoError(t, os.Symlink(deep+"/../"+name+"/../gone.m4b", l))
			got, err := ResolveExistingPrefix(l)
			// The name does not exist, so a ".." after it fails closed.
			require.Error(t, err, "got %q", got)

			// The name as the last component is kept whole.
			l2 := filepath.Join(f.arkham, "dangling2-"+name+".m4b")
			require.NoError(t, os.Symlink(filepath.Join(f.arkham, name), l2))
			got, err = ResolveExistingPrefix(l2)
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(realArkham, name), got)
		})
	}
}
