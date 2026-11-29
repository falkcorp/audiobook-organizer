// file: internal/repairs/guards_dotdot_test.go
// version: 1.0.0
// guid: 91c4d7e2-6b3a-4a58-8f0d-2e5a7c9b1d36
// last-edited: 2026-11-29

package repairs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A dangling link whose text has a ".." after a linked folder names the place
// the kernel reaches, not the one a textual join collapses it to. Here "sub"
// points into books/itunes/**, so "sub/../gone.m4b" is a file in the iTunes
// tree even though the collapsed spelling sits in a plain folder.
func TestPathResolver_DotDotAfterALinkedFolderIsApplied(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	itunes := filepath.Join(root, "books", "itunes", "Real")
	deep := filepath.Join(itunes, "deep")
	require.NoError(t, os.MkdirAll(deep, 0o755))
	plain := filepath.Join(root, "lib", "Plain")
	require.NoError(t, os.MkdirAll(plain, 0o755))
	sub := filepath.Join(plain, "sub")
	require.NoError(t, os.Symlink(deep, sub))
	require.NoError(t, os.WriteFile(filepath.Join(plain, "afile.m4b"), []byte("x"), 0o644))

	for name, text := range map[string]string{
		"relative": "sub/../gone.m4b",
		"absolute": sub + "/../gone.m4b",
		"doubled":  "sub//./../gone.m4b",
	} {
		t.Run(name, func(t *testing.T) {
			link := filepath.Join(plain, "dead-"+name+".m4b")
			require.NoError(t, os.Symlink(text, link))
			k, why := GuardBookPathsWith(NewPathResolver(), "b", []string{link}, "")
			require.Equal(t, SkipITunes, k, "%s: %s", link, why)
		})
	}
	// Nested: a link to a link with such a text.
	hop := filepath.Join(plain, "hop.m4b")
	require.NoError(t, os.Symlink("sub/../gone.m4b", hop))
	outer := filepath.Join(plain, "outer.m4b")
	require.NoError(t, os.Symlink(hop, outer))
	k, why := GuardBookPathsWith(NewPathResolver(), "b", []string{outer}, "")
	require.Equal(t, SkipITunes, k, why)
}

// Controls: a ".." after a plain folder stays plain, and a leading ".." still
// reaches the iTunes tree.
func TestPathResolver_DotDotAfterAPlainFolderStaysPlain(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	itunes := filepath.Join(root, "books", "itunes", "Real")
	require.NoError(t, os.MkdirAll(itunes, 0o755))
	plain := filepath.Join(root, "lib", "Plain")
	require.NoError(t, os.MkdirAll(filepath.Join(plain, "inner"), 0o755))

	plainLink := filepath.Join(plain, "dead-plain.m4b")
	require.NoError(t, os.Symlink("inner/../gone.m4b", plainLink))
	k, why := GuardBookPathsWith(NewPathResolver(), "b", []string{plainLink}, "")
	require.Empty(t, k, why)

	leading := filepath.Join(plain, "dead-leading.m4b")
	require.NoError(t, os.Symlink("../../books/itunes/Real/gone.m4b", leading))
	k, why = GuardBookPathsWith(NewPathResolver(), "b", []string{leading}, "")
	require.Equal(t, SkipITunes, k, why)
}

// A ".." after something the kernel cannot walk through cannot be placed, so
// the guard refuses (the path is unreadable to it) rather than judge a guess.
func TestPathResolver_DotDotAfterANonFolderIsDoubt(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	plain := filepath.Join(root, "lib", "Plain")
	require.NoError(t, os.MkdirAll(plain, 0o755))
	file := filepath.Join(plain, "afile.m4b")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))

	for name, text := range map[string]string{
		"a file":    "afile.m4b/../gone.m4b",
		"a missing": "nope/../gone.m4b",
	} {
		link := filepath.Join(plain, "dead-"+name+".m4b")
		require.NoError(t, os.Symlink(text, link))
		k, _ := GuardBookPathsWith(NewPathResolver(), "b", []string{link}, "")
		require.Equal(t, SkipGuardUnreadable, k, name)
	}
}
