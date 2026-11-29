// file: internal/repairs/guards_dotdot_test.go
// version: 1.0.0
// guid: 91c4d7e2-6b3a-4a58-8f0d-2e5a7c9b1d36
// last-edited: 2026-11-29

package repairs

import (
	"os"
	"path/filepath"
	"testing"
	"time"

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

// The joined spelling of a dead link's text is still protected: a link whose
// text has a ".." protects at least what it protected when the text was only
// joined to the link's folder, and what the kernel reaches too. Each row pairs
// a spelling the guard must still match (the joined one) with a real target
// that is neutral, so only the joined spelling can trigger it.
func TestFollow_DotDotKeepsTheJoinedSpellingProtected(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	neutral := filepath.Join(root, "lib", "Neutral")
	require.NoError(t, os.MkdirAll(filepath.Join(neutral, "plain"), 0o755))
	plain := filepath.Join(root, "lib", "Plain")
	require.NoError(t, os.MkdirAll(plain, 0o755))
	require.NoError(t, os.Symlink(neutral, filepath.Join(plain, "Doctor Who")))
	itunes := filepath.Join(root, "books", "itunes")
	require.NoError(t, os.MkdirAll(itunes, 0o755))
	require.NoError(t, os.Symlink(neutral, filepath.Join(itunes, "sub")))

	for _, tc := range []struct{ name, text, want string }{
		{"franchise folder, dotdot", "Doctor Who/plain/../gone.m4b", SkipOwnerManual},
		{"franchise folder, no dotdot", "Doctor Who/gone.m4b", SkipOwnerManual},
		{"iTunes-spelled, dotdot", filepath.Join(itunes, "sub") + "/plain/../gone.m4b", SkipITunes},
		{"iTunes-spelled, no dotdot", filepath.Join(itunes, "sub") + "/gone.m4b", SkipITunes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(plain, "dead-"+tc.name+".m4b")
			require.NoError(t, os.Symlink(tc.text, link))
			k, why := GuardBookPathsWith(NewPathResolver(), "b", []string{link}, "")
			require.Equal(t, tc.want, k, why)
		})
	}
}

// Links that point at each other through ".." texts end the walk: each walk
// has a visited set of its own, so neither can loop.
func TestFollow_DotDotLinkLoopTerminates(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	deep := filepath.Join(root, "lib", "Neutral", "deep")
	require.NoError(t, os.MkdirAll(deep, 0o755))
	plain := filepath.Join(root, "lib", "Plain")
	require.NoError(t, os.MkdirAll(plain, 0o755))
	require.NoError(t, os.Symlink(deep, filepath.Join(plain, "sub")))
	a, b := filepath.Join(plain, "a.m4b"), filepath.Join(plain, "b.m4b")
	require.NoError(t, os.Symlink("sub/../b.m4b", a))
	require.NoError(t, os.Symlink("sub/../a.m4b", b))
	done := make(chan struct{})
	go func() {
		defer close(done)
		GuardBookPathsWith(NewPathResolver(), "b", []string{a}, "")
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the walk of two links that name each other did not end")
	}
}

// A link whose folder is gone by the time its text is applied is doubt: where
// a relative text starts is unknown, and the link's own textual folder is a
// guess.
func TestFollow_VanishedLinkFolderIsDoubt(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	r := NewPathResolver()
	r.readlink = func(string) (string, error) { return "gone.m4b", nil }
	w := &resolveWalk{hops: maxLinkHops, visited: map[string]bool{}}
	out, err := r.follow(filepath.Join(root, "vanished", "L.m4b"), w)
	require.Error(t, err)
	require.Empty(t, out, "no textual guess of the folder is returned")
}
